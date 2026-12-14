package main

import (
	"context"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"MyProxy/internal/config"
	"MyProxy/internal/pool"
	mapper "MyProxy/pkg/mapper"
	"MyProxy/pkg/observability"
	my "MyProxy/pkg/protocol/mysql"
	"MyProxy/pkg/replication"
	"MyProxy/pkg/reqtrack"
	"MyProxy/pkg/schema"
	"MyProxy/pkg/session"
	"MyProxy/pkg/sqlrewrite"

	gomysql "github.com/go-mysql-org/go-mysql/mysql"
	"github.com/go-mysql-org/go-mysql/server"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"go.uber.org/zap"
)

var (
	configFile = flag.String("config", "configs/config.yaml", "Path to configuration file")
	version    = "dev"
	commit     = "none"
	date       = "unknown"
)

func frontendAuthCredentials(cfg *config.Config) (string, string) {
	return cfg.Postgres.User, cfg.Postgres.Password
}

func main() {
	flag.Parse()

	fmt.Printf("AProxy %s (commit: %s, built: %s)\n", version, commit, date)

	cfg, err := config.LoadConfig(*configFile)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Failed to load config: %v\n", err)
		os.Exit(1)
	}

	if err := cfg.Validate(); err != nil {
		fmt.Fprintf(os.Stderr, "Invalid config: %v\n", err)
		os.Exit(1)
	}

	logger, err := observability.NewLogger(
		cfg.Observability.LogLevel,
		cfg.Observability.LogFormat,
		cfg.Observability.RedactParameters,
	)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Failed to create logger: %v\n", err)
		os.Exit(1)
	}
	defer logger.Sync()

	logger.Info("Starting AProxy",
		zap.String("version", version),
		zap.String("commit", commit),
		zap.String("date", date),
	)

	metrics := observability.NewMetrics()

	pgPool, err := pool.NewPool(&pool.Config{
		Host:        cfg.Postgres.Host,
		Port:        cfg.Postgres.Port,
		Database:    cfg.Postgres.Database,
		User:        cfg.Postgres.User,
		Password:    cfg.Postgres.Password,
		SSLMode:     cfg.Postgres.SSLMode,
		MaxPoolSize: cfg.Postgres.MaxPoolSize,
		Mode:        pool.ConnectionMode(cfg.Postgres.ConnectionMode),
	})
	if err != nil {
		logger.Fatal("Failed to create PostgreSQL pool", zap.Error(err))
	}
	defer pgPool.Close()

	logger.Info("PostgreSQL connection pool initialized",
		zap.String("host", cfg.Postgres.Host),
		zap.Int("port", cfg.Postgres.Port),
		zap.String("database", cfg.Postgres.Database),
		zap.String("mode", cfg.Postgres.ConnectionMode),
	)

	ctx := context.Background()
	if err := pgPool.Ping(ctx); err != nil {
		logger.Fatal("Failed to ping PostgreSQL", zap.Error(err))
	}
	logger.Info("PostgreSQL connection verified")

	// Initialize global schema cache
	if cfg.SchemaCache.Enabled {
		schema.InitGlobalCache(cfg.SchemaCache.TTL)
		logger.Info("Global schema cache initialized",
			zap.Duration("ttl", cfg.SchemaCache.TTL),
			zap.Int("max_entries", cfg.SchemaCache.MaxEntries),
		)
	}

	sessionMgr := session.NewManager()

	// Identifier-case resolver: per-database policies from config. nacos
	// stores all-lowercase names (its DDL is lowercase) → fold; td_*
	// databases store camelCase ("Id", "CreateTime") → resolve against
	// that database's pg_catalog so every client casing (Java Connector/J,
	// .NET NPoco) maps to the stored one. See internal/config for policies.
	identCache := mapper.NewIdentifierCaseCache(pgPool, cfg.Postgres.Database)
	identCache.SetOnRefresh(func(db string, err error) {
		if err != nil {
			logger.Error("identifier case catalog load failed",
				zap.String("database", db), zap.Error(err))
			return
		}
		dbs, total := identCache.Stats()
		logger.Info("identifier case catalog loaded",
			zap.String("database", db),
			zap.Int("databases", dbs),
			zap.Int("identifiers", total))
	})
	caseResolver := cfg.IdentifierCase.BuildResolver(cfg.Postgres.Database, identCache.Resolver())
	rewriter := sqlrewrite.NewRewriterWithResolver(cfg.SQLRewrite.Enabled, caseResolver)

	// Enable debug timing via environment variable APROXY_DEBUG_REWRITE_TIMING=1
	// This helps identify slow SQL rewrites and validate the large SQL threshold
	if os.Getenv("APROXY_DEBUG_REWRITE_TIMING") == "1" {
		rewriter.EnableDebugTiming(10 * time.Millisecond) // Log rewrites slower than 10ms
		logger.Info("SQL rewrite timing debug enabled")
	}

	// Initialize replication server if configured
	var replServer *replication.Server
	if cfg.Binlog.Enabled {
		replCfg := &replication.ServerConfig{
			Enabled:           true,
			ServerID:          1,
			PGHost:            cfg.Postgres.Host,
			PGPort:            cfg.Postgres.Port,
			PGUser:            cfg.Postgres.User,
			PGPassword:        cfg.Postgres.Password,
			PGDatabase:        cfg.Postgres.Database,
			PGSlotName:        "aproxy_cdc",
			PGPublicationName: "aproxy_pub",
			BinlogFilename:    "mysql-bin.000001",
			BinlogPosition:    4,
		}
		var err error
		replServer, err = replication.NewServer(replCfg, logger.Logger, metrics)
		if err != nil {
			logger.Error("Failed to initialize replication server", zap.Error(err))
		} else {
			// Start the replication server to begin streaming PostgreSQL changes
			if err := replServer.Start(); err != nil {
				logger.Error("Failed to start replication server", zap.Error(err))
			} else {
				logger.Info("MySQL binlog replication server started",
					zap.Uint32("server_id", replCfg.ServerID),
				)
			}
		}
	}

	handler := my.NewHandler(pgPool, sessionMgr, rewriter, metrics, logger, cfg.SQLRewrite.DebugSQL, replServer, identCache)
	authUser, authPassword := frontendAuthCredentials(cfg)

	// Advertise the configured MySQL version and collation in the handshake
	// packet. go-mysql's defaults are "8.0.11" + collation 255
	// (utf8mb4_0900_ai_ci), but the emulation layer is MySQL 5.7-shaped: an
	// 8.0 identity induces 8.0-specific client behavior in Connector/J and
	// mysqldump, and collation 255 is unknown to Connector/J 5.1 (Azkaban),
	// which NPEs in getServerCharacterEncoding during the handshake. The
	// configured collation (default 45 = utf8mb4_general_ci) keeps every
	// driver from 5.1 up connecting. mysql_native_password keeps old
	// drivers connecting; TLS is not offered (generate certs and pass a
	// tlsConfig here to enable it).
	mysqlServer := server.NewServer(
		cfg.Server.MySQLVersion,
		cfg.Server.MySQLCollationID,
		gomysql.AUTH_NATIVE_PASSWORD,
		nil,
		nil,
	)

	// Keep @@version consistent with the handshake version: answering with
	// the PostgreSQL version string would confuse clients that parse it.
	mapper.SetInternalVar("version", cfg.Server.MySQLVersion)

	logger.Info("MySQL protocol identity",
		zap.String("mysql_version", cfg.Server.MySQLVersion),
		zap.Uint8("collation_id", cfg.Server.MySQLCollationID),
		zap.String("auth_method", gomysql.AUTH_NATIVE_PASSWORD),
	)

	addr := fmt.Sprintf("%s:%d", cfg.Server.Host, cfg.Server.Port)

	go func() {
		metricsAddr := fmt.Sprintf(":%d", cfg.Observability.MetricsPort)
		logger.Info("Starting metrics server", zap.String("addr", metricsAddr))

		http.Handle("/metrics", promhttp.Handler())
		http.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
			if err := pgPool.Ping(r.Context()); err != nil {
				w.WriteHeader(http.StatusServiceUnavailable)
				w.Write([]byte("PostgreSQL unhealthy"))
				return
			}
			w.WriteHeader(http.StatusOK)
			w.Write([]byte("OK"))
		})

		// Debug endpoints for monitoring slow requests
		// GET /debug/slow-requests?threshold=1s - returns requests running longer than threshold
		// GET /debug/requests - returns all in-flight requests
		http.HandleFunc("/debug/slow-requests", reqtrack.HTTPHandler())
		http.HandleFunc("/debug/requests", reqtrack.AllRequestsHandler())

		if err := http.ListenAndServe(metricsAddr, nil); err != nil {
			logger.Error("Metrics server error", zap.Error(err))
		}
	}()

	go func() {
		logger.Info("Starting MySQL protocol server", zap.String("addr", addr))

		listener, err := net.Listen("tcp", addr)
		if err != nil {
			logger.Fatal("Failed to create MySQL listener", zap.Error(err))
		}
		defer listener.Close()

		for {
			conn, err := listener.Accept()
			if err != nil {
				logger.Error("Failed to accept connection", zap.Error(err))
				continue
			}

			go func(c net.Conn) {
				defer c.Close()

				connHandler, err := handler.NewConnection(c)
				if err != nil {
					logger.Error("Failed to create connection handler", zap.Error(err))
					return
				}

				// Release this session's resources on every exit path.
				// Polite clients release via COM_QUIT; clients that vanish
				// without it (crash, container kill, TCP reset) previously
				// leaked their dedicated PostgreSQL connection — crash-restart
				// loops exhaust the server with 53300 "too many clients"
				// (observed with Azkaban). Close is idempotent, so the
				// COM_QUIT path firing first is fine.
				if ch, ok := connHandler.(*my.ConnectionHandler); ok {
					defer ch.Close()
				}

					mysqlConn, err := mysqlServer.NewConn(c, authUser, authPassword, connHandler)
				if err != nil {
					// A client that vanishes mid-handshake (TCP health probes,
					// port scanners, LB checks) surfaces as an EOF here. Real
					// MySQL logs those at note level; keep them at Debug so
					// operational logs stay clean. Genuine handshake/auth
					// failures still log at Error.
					if strings.Contains(err.Error(), "EOF") {
						logger.Debug("Client disconnected during handshake", zap.Error(err))
					} else {
						logger.Error("Failed to create MySQL connection", zap.Error(err))
					}
					return
				}

				for {
					if err := mysqlConn.HandleCommand(); err != nil {
						logger.Debug("Connection closed", zap.Error(err))
						return
					}
				}
			}(conn)
		}
	}()

	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, os.Interrupt, syscall.SIGTERM)
	sig := <-sigChan

	logger.Info("Received shutdown signal", zap.String("signal", sig.String()))

	logger.Info("Closing active sessions")
	sessions := sessionMgr.GetAllSessions()
	for _, sess := range sessions {
		sessionMgr.RemoveSession(sess.ID)
	}

	logger.Info("Shutdown complete")
}

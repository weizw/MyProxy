package pool

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type ConnectionMode string

const (
	ModeSessionAffinity ConnectionMode = "session_affinity"
	ModePooled          ConnectionMode = "pooled"
	ModeHybrid          ConnectionMode = "hybrid"
)

type Config struct {
	Host        string
	Port        int
	Database    string
	User        string
	Password    string
	SSLMode     string
	MaxPoolSize int
	Mode        ConnectionMode
}

// sessionConn tracks the dedicated connection of a MySQL session and the
// PG database it is attached to (a session switches databases on USE).
type sessionConn struct {
	conn     *pgx.Conn
	database string
}

type Pool struct {
	config *Config
	pool   *pgxpool.Pool
	mode   ConnectionMode

	sessionConns map[string]*sessionConn
	mu           sync.RWMutex
}

func NewPool(cfg *Config) (*Pool, error) {
	connString := fmt.Sprintf(
		"postgres://%s:%s@%s:%d/%s?sslmode=%s",
		cfg.User,
		cfg.Password,
		cfg.Host,
		cfg.Port,
		cfg.Database,
		cfg.SSLMode,
	)

	poolConfig, err := pgxpool.ParseConfig(connString)
	if err != nil {
		return nil, fmt.Errorf("failed to parse connection string: %w", err)
	}

	poolConfig.MaxConns = int32(cfg.MaxPoolSize)
	poolConfig.MinConns = 1
	poolConfig.MaxConnLifetime = time.Hour
	poolConfig.MaxConnIdleTime = 30 * time.Minute
	poolConfig.HealthCheckPeriod = time.Minute

	// Force Text Format for all fields to avoid Binary Format issues with DECIMAL/NUMERIC
	// Binary Format (Format=1) causes "busy buffer" errors because BuildSimpleTextResultset
	// expects Text Format (Format=0) data. Simple Query Protocol always uses Text Format.
	poolConfig.ConnConfig.DefaultQueryExecMode = pgx.QueryExecModeSimpleProtocol

	// Set PostgreSQL timezone to system local timezone
	// This ensures LOCALTIMESTAMP and timestamp values match the system timezone
	poolConfig.AfterConnect = func(ctx context.Context, conn *pgx.Conn) error {
		// Get local timezone offset hours
		_, offset := time.Now().Zone()
		offsetHours := offset / 3600
		// Use numeric timezone like '+08' or '-05'
		tz := fmt.Sprintf("%+03d", offsetHours)
		_, err := conn.Exec(ctx, "SET timezone = '"+tz+"'")
		return err
	}

	ctx := context.Background()
	pool, err := pgxpool.NewWithConfig(ctx, poolConfig)
	if err != nil {
		return nil, fmt.Errorf("failed to create connection pool: %w", err)
	}

	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("failed to ping PostgreSQL: %w", err)
	}

	return &Pool{
		config:       cfg,
		pool:         pool,
		mode:         cfg.Mode,
		sessionConns: make(map[string]*sessionConn),
	}, nil
}

func (p *Pool) AcquireForSession(ctx context.Context, sessionID string) (*pgx.Conn, error) {
	return p.AcquireForSessionInDatabase(ctx, sessionID, p.config.Database)
}

// AcquireForSessionInDatabase returns the session's dedicated connection,
// attached to the requested database. If the session already holds a
// connection to a different database (the client issued USE <other-db>),
// the old connection is closed and a new one is created. In pooled mode a
// connection is drawn from the per-database shared pool. The database must
// be a validated name (the caller resolves and rejects unknown names).
func (p *Pool) AcquireForSessionInDatabase(ctx context.Context, sessionID, database string) (*pgx.Conn, error) {
	if database == "" {
		database = p.config.Database
	}

	if p.mode == ModeSessionAffinity || p.mode == ModeHybrid {
		p.mu.Lock()
		defer p.mu.Unlock()

		if sc, exists := p.sessionConns[sessionID]; exists {
			if sc.database == database {
				return sc.conn, nil
			}
			// Database switch: drop the old connection (the session cannot
			// be in a transaction — the handler rejects USE then).
			sc.conn.Close(context.Background())
			delete(p.sessionConns, sessionID)
		}

		conn, err := p.connectDedicated(ctx, database)
		if err != nil {
			return nil, err
		}

		p.sessionConns[sessionID] = &sessionConn{conn: conn, database: database}
		return conn, nil
	}

	// Pooled mode: reuse the shared pool for the configured database; for
	// other databases fall back to a dedicated connection per session
	// (MySQL sessions need a stable search_path, which pooled connections
	// cannot guarantee across databases).
	if database == p.config.Database {
		conn, err := p.pool.Acquire(ctx)
		if err != nil {
			return nil, fmt.Errorf("failed to acquire connection from pool: %w", err)
		}
		return conn.Conn(), nil
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	if sc, exists := p.sessionConns[sessionID]; exists {
		if sc.database == database {
			return sc.conn, nil
		}
		sc.conn.Close(context.Background())
		delete(p.sessionConns, sessionID)
	}
	conn, err := p.connectDedicated(ctx, database)
	if err != nil {
		return nil, err
	}
	p.sessionConns[sessionID] = &sessionConn{conn: conn, database: database}
	return conn, nil
}

// DefaultDatabase returns the database configured in the pool.
func (p *Pool) DefaultDatabase() string {
	return p.config.Database
}

// QueryCatalog runs a one-shot catalog query on a standalone connection
// to the given database ("" = the configured default) and invokes onRow
// for each result row with its two string columns. It implements
// mapper.CatalogQuerier for the identifier-case resolver; the temporary
// connection never disturbs session connections or search_path.
//
// Row iteration (Next/Scan) lives HERE by design: the earlier contract
// handed raw pgx.Rows to the caller, whose callback scanned without
// calling Next — pgx rejects that with "number of field descriptions
// must equal number of values" (values stay empty until Next), so every
// catalog load failed and the resolver degraded to a no-op.
//
// The catalog connection uses the extended protocol (not the Simple
// Protocol of session connections): explicit Parse/Describe/Bind/Execute
// gives exact row descriptions for one-shot metadata reads.
func (p *Pool) QueryCatalog(ctx context.Context, database, sql string, onRow func(table, column string) error) error {
	if database == "" {
		database = p.config.Database
	}
	conn, err := p.connectCatalog(ctx, database)
	if err != nil {
		return err
	}
	defer conn.Close(ctx)

	rows, err := conn.Query(ctx, sql)
	if err != nil {
		return err
	}
	defer rows.Close()

	for rows.Next() {
		var table, column string
		if err := rows.Scan(&table, &column); err != nil {
			return err
		}
		if err := onRow(table, column); err != nil {
			return err
		}
	}
	return rows.Err()
}

// connectCatalog opens a dedicated connection configured for the extended
// protocol (see QueryCatalog for why it differs from connectDedicated).
func (p *Pool) connectCatalog(ctx context.Context, database string) (*pgx.Conn, error) {
	connString := fmt.Sprintf(
		"postgres://%s:%s@%s:%d/%s?sslmode=%s",
		p.config.User,
		p.config.Password,
		p.config.Host,
		p.config.Port,
		database,
		p.config.SSLMode,
	)
	connConfig, err := pgx.ParseConfig(connString)
	if err != nil {
		return nil, fmt.Errorf("failed to parse connection string: %w", err)
	}
	// Default mode (extended protocol with statement description).
	connConfig.DefaultQueryExecMode = pgx.QueryExecModeExec

	conn, err := pgx.ConnectConfig(ctx, connConfig)
	if err != nil {
		return nil, fmt.Errorf("failed to create catalog connection: %w", err)
	}
	return conn, nil
}

// ConnectTemporary opens a standalone connection to the given database,
// detached from any session. Callers must Close it when done. Used for
// cross-database metadata queries (SHOW TABLES FROM <other-db>) that must
// not disturb the session's connection or search_path.
func (p *Pool) ConnectTemporary(ctx context.Context, database string) (*pgx.Conn, error) {
	return p.connectDedicated(ctx, database)
}

// connectDedicated opens a new dedicated connection to the given database
// configured for the Simple Query Protocol (Text Format) and the local
// timezone, matching the pool's connection settings.
func (p *Pool) connectDedicated(ctx context.Context, database string) (*pgx.Conn, error) {
	connString := fmt.Sprintf(
		"postgres://%s:%s@%s:%d/%s?sslmode=%s",
		p.config.User,
		p.config.Password,
		p.config.Host,
		p.config.Port,
		database,
		p.config.SSLMode,
	)

	// Parse and configure connection to use Simple Query Protocol (Text Format)
	connConfig, err := pgx.ParseConfig(connString)
	if err != nil {
		return nil, fmt.Errorf("failed to parse connection string: %w", err)
	}
	connConfig.DefaultQueryExecMode = pgx.QueryExecModeSimpleProtocol

	conn, err := pgx.ConnectConfig(ctx, connConfig)
	if err != nil {
		return nil, fmt.Errorf("failed to create dedicated connection: %w", err)
	}

	// Set timezone to match system local timezone
	_, offset := time.Now().Zone()
	offsetHours := offset / 3600
	tz := fmt.Sprintf("%+03d", offsetHours)
	if _, err := conn.Exec(ctx, "SET timezone = '"+tz+"'"); err != nil {
		conn.Close(ctx)
		return nil, fmt.Errorf("failed to set timezone: %w", err)
	}

	return conn, nil
}

func (p *Pool) ReleaseForSession(sessionID string) error {
	p.mu.Lock()
	defer p.mu.Unlock()

	if sc, exists := p.sessionConns[sessionID]; exists {
		ctx := context.Background()
		err := sc.conn.Close(ctx)
		delete(p.sessionConns, sessionID)
		return err
	}

	return nil
}

func (p *Pool) Stat() *pgxpool.Stat {
	return p.pool.Stat()
}

func (p *Pool) Close() {
	p.mu.Lock()
	defer p.mu.Unlock()

	ctx := context.Background()
	for sessionID, sc := range p.sessionConns {
		sc.conn.Close(ctx)
		delete(p.sessionConns, sessionID)
	}

	p.pool.Close()
}

func (p *Pool) Ping(ctx context.Context) error {
	return p.pool.Ping(ctx)
}

func (p *Pool) GetSessionConnectionCount() int {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return len(p.sessionConns)
}

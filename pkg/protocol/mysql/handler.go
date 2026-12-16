package mysql

import (
	"context"
	"encoding/binary"
	"fmt"
	"net"
	"strings"
	"sync"
	"time"

	"MyProxy/internal/pool"
	"MyProxy/pkg/admin"
	"MyProxy/pkg/mapper"
	"MyProxy/pkg/observability"
	"MyProxy/pkg/replication"
	"MyProxy/pkg/reqtrack"
	"MyProxy/pkg/schema"
	"MyProxy/pkg/session"
	"MyProxy/pkg/sqlrewrite"
	"github.com/go-mysql-org/go-mysql/mysql"
	"github.com/go-mysql-org/go-mysql/server"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"go.uber.org/zap"
)

type Handler struct {
	pgPool           *pool.Pool
	sessionMgr       *session.Manager
	rewriter         *sqlrewrite.Rewriter
	stmtParser       *sqlrewrite.StmtParser
	typeMapper       *mapper.TypeMapper
	errorMapper      *mapper.ErrorMapper
	showEmulator     *mapper.ShowEmulator
	identCache       *mapper.IdentifierCaseCache // identifier-case catalog cache (DDL-invalidated)
	replAdmin  *admin.ReplicationAdmin
	metrics    *observability.Metrics
	logger     *observability.Logger
	debugSQL   bool
	replServer *replication.Server // MySQL binlog replication server
}

func NewHandler(
	pgPool *pool.Pool,
	sessionMgr *session.Manager,
	rewriter *sqlrewrite.Rewriter,
	metrics *observability.Metrics,
	logger *observability.Logger,
	debugSQL bool,
	replServer *replication.Server,
	identCache *mapper.IdentifierCaseCache,
) *Handler {
	return &Handler{
		pgPool:           pgPool,
		sessionMgr:       sessionMgr,
		rewriter:         rewriter,
		stmtParser:       sqlrewrite.NewStmtParser(),
		identCache:       identCache,
		typeMapper:       mapper.NewTypeMapper(),
		errorMapper:      mapper.NewErrorMapper(),
		showEmulator:     mapper.NewShowEmulator(),
		replAdmin:  admin.NewReplicationAdmin(),
		metrics:    metrics,
		logger:     logger,
		debugSQL:   debugSQL,
		replServer: replServer,
	}
}

// SetReplicationServer sets the replication server for handling COM_BINLOG_DUMP
func (h *Handler) SetReplicationServer(server *replication.Server) {
	h.replServer = server
}

func (h *Handler) NewConnection(conn net.Conn) (server.Handler, error) {
	remoteAddr := conn.RemoteAddr().String()
	host, _, _ := net.SplitHostPort(remoteAddr)

	sess := session.NewSession("", "", host)
	h.sessionMgr.AddSession(sess)
	h.metrics.IncActiveConnections()

	return &ConnectionHandler{
		handler: h,
		session: sess,
		conn:    conn,
	}, nil
}

type ConnectionHandler struct {
	handler       *Handler
	session       *session.Session
	conn          net.Conn
	pgConn        *pgx.Conn
	pgDatabase    string // PG database the session connection is attached to
	searchPathSet bool   // true after SET search_path has been executed
	closeOnce     sync.Once
}

// ensurePGConn acquires the session's PostgreSQL connection and resolves
// the MySQL session database into a (database, schema) target, switching
// the connection across cluster databases when the client selected one.
// This is the single entry point for connection acquisition.
func (ch *ConnectionHandler) ensurePGConn(ctx context.Context) error {
	if err := ch.ensureBaseConn(ctx); err != nil {
		return err
	}

	if !ch.searchPathSet {
		database := ch.pgDatabase
		schema := "public"
		if name := ch.session.Database; name != "" {
			if db, sch, ok := ch.resolveDatabaseTarget(ctx, name); ok {
				database, schema = db, sch
			} else {
				// A name recorded at handshake time (go-mysql calls UseDB
				// without validation) may not exist; fall back instead of
				// failing every query with "relation <db>.<t> does not exist".
				ch.handler.logger.Warn("Unknown database in session, falling back to default",
					zap.String("database", name))
				ch.session.Database = ""
			}
		}

		if err := ch.switchConnectionTo(ctx, database, schema); err != nil {
			return err
		}
		ch.searchPathSet = true
	}

	return nil
}

// ensureBaseConn acquires the session's connection on the configured
// database if none is held yet.
func (ch *ConnectionHandler) ensureBaseConn(ctx context.Context) error {
	if ch.pgConn == nil {
		conn, err := ch.handler.pgPool.AcquireForSession(ctx, ch.session.ID)
		if err != nil {
			ch.handler.metrics.IncErrors("connection")
			ch.handler.logger.LogError(ch.session.ID, ch.session.User, ch.session.ClientAddr, "connection", err)
			return err
		}
		ch.pgConn = conn
		ch.session.SetPGConn(conn)
		ch.pgDatabase = ch.handler.pgPool.DefaultDatabase()
		ch.searchPathSet = false
	}
	return nil
}

// switchConnectionTo attaches the session connection to the requested
// database (reconnecting when the target differs) and applies the schema
// search_path. The database must already be a validated name.
func (ch *ConnectionHandler) switchConnectionTo(ctx context.Context, database, schema string) error {
	if ch.pgDatabase != database {
		conn, err := ch.handler.pgPool.AcquireForSessionInDatabase(ctx, ch.session.ID, database)
		if err != nil {
			ch.handler.metrics.IncErrors("connection")
			return err
		}
		ch.pgConn = conn
		ch.session.SetPGConn(conn)
		ch.pgDatabase = database
	}
	// Quoted identifier: an unquoted SET search_path allows SQL injection
	// from client input and breaks names with spaces or quotes.
	if _, err := ch.pgConn.Exec(ctx, mapper.BuildUseSearchPathSQL(schema)); err != nil {
		return fmt.Errorf("failed to set search_path to %s: %w", schema, err)
	}
	// The schema cache keys on the real PG schema (not the MySQL database
	// name), so the session must know it for auto-increment detection.
	ch.session.SetPGSchema(schema)
	return nil
}

// resolveDatabaseTarget maps a MySQL database name to a (database, schema)
// target: "db.schema" form, a cluster database name (defaults to public),
// or a schema in the current database. Hidden system schemas/databases are
// rejected. ok=false means the name does not exist.
func (ch *ConnectionHandler) resolveDatabaseTarget(ctx context.Context, name string) (database, schema string, ok bool) {
	name = strings.TrimSpace(name)
	if name == "" {
		return "", "", false
	}

	// "db.schema" needs no catalog lookup.
	if strings.Contains(name, ".") {
		return mapper.ResolveDatabaseTargetDecision(name, ch.currentDatabase(), false, false)
	}

	if mapper.IsHiddenSystemSchema(name) || mapper.IsHiddenPGDatabase(name) {
		return "", "", false
	}

	if err := ch.ensureBaseConn(ctx); err != nil {
		return "", "", false
	}

	var isDatabase, isSchema bool
	if err := ch.pgConn.QueryRow(ctx, mapper.BuildTargetKindQuery(), name).Scan(&isDatabase, &isSchema); err != nil {
		return "", "", false
	}
	return mapper.ResolveDatabaseTargetDecision(name, ch.currentDatabase(), isDatabase, isSchema)
}

// currentDatabase returns the PG database the session connection is
// attached to.
func (ch *ConnectionHandler) currentDatabase() string {
	if ch.pgDatabase != "" {
		return ch.pgDatabase
	}
	return ch.handler.pgPool.DefaultDatabase()
}

// UseDB records the database selected at handshake time. Validation and
// connection switching happen lazily on the first query (ensurePGConn).
func (ch *ConnectionHandler) UseDB(dbName string) error {
	// Defensive: go-mysql calls UseDB at handshake (never in a
	// transaction), but the API contract keeps MySQL's rule that the
	// database cannot change mid-transaction.
	if ch.session.InTransaction {
		return mysql.NewError(mysql.ER_UNKNOWN_ERROR, "cannot change database while transaction is active")
	}

	ch.session.Database = dbName
	ch.searchPathSet = false // re-resolve on next query
	return nil
}

func (ch *ConnectionHandler) HandleQuery(query string) (*mysql.Result, error) {
	startTime := time.Now()
	ch.handler.metrics.IncTotalQueries()

	// Track request for monitoring slow queries
	reqID := reqtrack.GetTracker().StartRequest(ch.session.ID, query)
	defer reqtrack.GetTracker().EndRequest(reqID)

	ctx := context.Background()

	if err := ch.ensurePGConn(ctx); err != nil {
		return nil, err
	}

	// Connector/J prefixes every query with a /* mysql-connector-java ... */
	// comment; statement dispatch below is prefix-based, so strip it first
	// (observed live: SHOW SESSION VARIABLES slipped past the SHOW router
	// and died on PostgreSQL with `syntax error at or near "VARIABLES"`).
	query = mapper.StripLeadingComments(query)

	// Multi-statement payloads: MySql.Data sends NPoco's Insert suffix as
	// ONE COM_QUERY (`INSERT ...;\nSELECT @@IDENTITY AS NewID`); the
	// rewrite pipeline below executes only the first parsed statement, and
	// the dropped suffix surfaced as ExecuteScalar null → long.Parse crash
	// in TD.Config. Split (string-aware), execute every statement, and
	// return the LAST statement's result — that is what batch-mode clients
	// (ExecuteScalar/DataReader.NextResult) consume after the OK packet.
	if stmts := mapper.SplitStatements(query); len(stmts) > 1 {
		var result *mysql.Result
		var execErr error
		for _, stmt := range stmts {
			result, execErr = ch.HandleQuery(stmt)
			if execErr != nil {
				return nil, execErr // abort on first failure, like MySQL
			}
		}
		return result, nil
	}

	// SHOW [FULL] TABLES and SHOW TABLE STATUS take a dedicated path: their
	// FROM/IN name may refer to another cluster database, which must be
	// resolved (and connected to) before the generic SHOW dispatcher runs.
	if mapper.IsShowTablesQuery(query) || mapper.IsShowTableStatusQuery(query) {
		return ch.handleShowTablesCommand(ctx, query, startTime)
	}

	// MySQL clients qualify table references with the current database
	// (SELECT * FROM `db`.`table`); in the PG mapping the tables live on
	// the connection's schema search_path and the qualifier would be read
	// as a nonexistent PG schema. Strip qualifiers naming the session
	// database. (The SHOW TABLES path above is unaffected: its FROM
	// carries a database name, never the db.table form.)
	query = mapper.StripCurrentDatabasePrefix(query, ch.session.Database)

	if ch.handler.rewriter.IsShowStatement(query) {
		return ch.handleShowCommand(ctx, query, startTime)
	}

	if ch.handler.rewriter.IsSetStatement(query) {
		return ch.handleSetCommand(ctx, query)
	}

	if ch.handler.rewriter.IsUseStatement(query) {
		return ch.handleUseCommand(ctx, query)
	}

	// Handle SELECT DATABASE() / SELECT SCHEMA(): answer from session state.
	// Forwarding lets PostgreSQL's MySQL-compat layer answer with its own
	// default ("def" on Vastbase), which GUI clients then adopt as the
	// current database.
	if _, _, ok := mapper.ParseSelectDatabaseQuery(query); ok {
		return ch.handleSelectDatabase(ctx, query, startTime)
	}

	// Handle CREATE DATABASE / DROP DATABASE → CREATE SCHEMA / DROP SCHEMA
	if isDatabaseStatement(query) {
		return ch.handleDatabaseCommand(ctx, query, startTime)
	}

	// Emulate MySQL-only information_schema tables (ENGINES, TABLES, ...)
	// queried directly by GUI clients such as Navicat: PostgreSQL lacks these
	// relations and would surface the error to the client as 1146.
	if mapper.IsInformationSchemaQuery(query) {
		return ch.handleInformationSchemaCommand(ctx, query, startTime)
	}

	// Handle SELECT @@global.xxx / SELECT @@xxx variable queries
	if result, handled := ch.handleSelectVariable(ctx, query); handled {
		return result, nil
	}

	// Handle transaction control statements
	if ch.handler.rewriter.IsBeginStatement(query) {
		if err := ch.session.BeginTransaction(); err != nil {
			ch.handler.metrics.IncErrors("transaction")
			ch.handler.logger.LogError(ch.session.ID, ch.session.User, ch.session.ClientAddr, "begin_transaction", err)
			return nil, mysql.NewError(mysql.ER_UNKNOWN_ERROR, err.Error())
		}
		ch.handler.logger.LogQuery(ch.session.ID, ch.session.User, ch.session.ClientAddr, query, time.Since(startTime).Seconds(), 0, nil)
		return &mysql.Result{Status: 0}, nil
	}

	if ch.handler.rewriter.IsCommitStatement(query) {
		if err := ch.session.CommitTransaction(); err != nil {
			ch.handler.metrics.IncErrors("transaction")
			ch.handler.logger.LogError(ch.session.ID, ch.session.User, ch.session.ClientAddr, "commit_transaction", err)
			return nil, mysql.NewError(mysql.ER_UNKNOWN_ERROR, err.Error())
		}
		ch.handler.logger.LogQuery(ch.session.ID, ch.session.User, ch.session.ClientAddr, query, time.Since(startTime).Seconds(), 0, nil)
		return &mysql.Result{Status: 0}, nil
	}

	if ch.handler.rewriter.IsRollbackStatement(query) {
		if err := ch.session.RollbackTransaction(); err != nil {
			ch.handler.metrics.IncErrors("transaction")
			ch.handler.logger.LogError(ch.session.ID, ch.session.User, ch.session.ClientAddr, "rollback_transaction", err)
			return nil, mysql.NewError(mysql.ER_UNKNOWN_ERROR, err.Error())
		}
		ch.handler.logger.LogQuery(ch.session.ID, ch.session.User, ch.session.ClientAddr, query, time.Since(startTime).Seconds(), 0, nil)
		return &mysql.Result{Status: 0}, nil
	}

	// Handle KILL command - map to pg_terminate_backend / pg_cancel_backend
	if isKillStatement(query) {
		return ch.handleKillCommand(ctx, query, startTime)
	}

	// Handle replication control commands (START/STOP SLAVE, CHANGE MASTER TO, etc.)
	if admin.IsReplicationCommand(query) {
		handled, err := ch.handler.replAdmin.HandleReplicationCommand(ctx, ch.pgConn, query)
		if handled {
			if err != nil {
				ch.handler.logger.Error("Replication command failed",
					zap.String("query", query), zap.Error(err))
				return nil, mysql.NewError(mysql.ER_UNKNOWN_ERROR, err.Error())
			}
			ch.handler.logger.Info("Replication command handled",
				zap.String("session_id", ch.session.ID),
				zap.String("query", query))
			ch.handler.logger.LogQuery(ch.session.ID, ch.session.User, ch.session.ClientAddr, query, time.Since(startTime).Seconds(), 0, nil)
			return &mysql.Result{Status: 0}, nil
		}
	}

	// Handle ACL commands (CREATE USER, GRANT, REVOKE, DROP USER, FLUSH PRIVILEGES)
	if sqlrewrite.IsACLCommand(query) {
		rewritten, handled := sqlrewrite.RewriteACL(query)
		if handled {
			if rewritten == "" {
				// FLUSH PRIVILEGES - no-op in PostgreSQL
				ch.handler.logger.LogQuery(ch.session.ID, ch.session.User, ch.session.ClientAddr, query, time.Since(startTime).Seconds(), 0, nil)
				return &mysql.Result{Status: 0}, nil
			}
			_, err := ch.pgConn.Exec(ctx, rewritten)
			if err != nil {
				ch.handler.logger.Error("ACL command failed",
					zap.String("mysql", query),
					zap.String("pg", rewritten),
					zap.Error(err))
				errorCode, errorMsg := ch.handler.errorMapper.MapError(err)
				return nil, mysql.NewError(errorCode, errorMsg)
			}
			ch.handler.logger.Info("ACL command handled",
				zap.String("mysql", query),
				zap.String("pg", rewritten))
			ch.handler.logger.LogQuery(ch.session.ID, ch.session.User, ch.session.ClientAddr, query, time.Since(startTime).Seconds(), 0, nil)
			return &mysql.Result{Status: 0}, nil
		}
	}

	// Handle FLUSH commands
	if isFlushStatement(query) {
		ch.handler.logger.Info("FLUSH command received (acknowledged)",
			zap.String("session_id", ch.session.ID),
			zap.String("query", query))
		ch.handler.logger.LogQuery(ch.session.ID, ch.session.User, ch.session.ClientAddr, query, time.Since(startTime).Seconds(), 0, nil)
		return &mysql.Result{Status: 0}, nil
	}

	// Handle ALTER TABLE ... DISCARD/IMPORT TABLESPACE
	// PostgreSQL doesn't support tablespace import/discard per table
	if isTablespaceStatement(query) {
		ch.handler.logger.Warn("TABLESPACE operation not supported in PostgreSQL",
			zap.String("session_id", ch.session.ID),
			zap.String("query", query))
		return nil, mysql.NewError(mysql.ER_NOT_SUPPORTED_YET,
			"ALTER TABLE ... DISCARD/IMPORT TABLESPACE is not supported (PostgreSQL does not have per-table tablespace import/export)")
	}

	// Detect unsupported MySQL features before rewriting
	unsupportedFeatures := ch.handler.rewriter.DetectUnsupported(query)
	if len(unsupportedFeatures) > 0 {
		for _, feature := range unsupportedFeatures {
			switch feature.Severity {
			case "error":
				ch.handler.logger.Error("Unsupported",
					zap.String("feature", feature.Feature),
					zap.String("category", feature.Category),
					zap.String("sql", feature.SQL),
					zap.String("suggestion", feature.Suggestion))
			case "warning":
				ch.handler.logger.Warn("Unsupported",
					zap.String("feature", feature.Feature),
					zap.String("category", feature.Category),
					zap.String("sql", feature.SQL),
					zap.String("suggestion", feature.Suggestion))
			case "info":
				ch.handler.logger.Info("Unsupported",
					zap.String("feature", feature.Feature),
					zap.String("category", feature.Category),
					zap.String("sql", feature.SQL),
					zap.String("suggestion", feature.Suggestion))
			}
		}
	}

	// Target database annotation: the identifier-case resolver consults
	// the catalog of the database this session is attached to (nacos
	// stores lowercase names, td_merchant/td_conf store camelCase).
	rewriteCtx := sqlrewrite.WithDatabase(ctx, ch.currentDatabase())

	rewrittenSQL, err := ch.handler.rewriter.Rewrite(rewriteCtx, query)
	if err != nil {
		ch.handler.metrics.IncErrors("rewrite")
		// Rewrite failures were previously returned to the client silently:
		// no query_error line appeared (the statement never reached
		// PostgreSQL), hiding real failures from the operator log.
		ch.handler.logger.LogError(ch.session.ID, ch.session.User, ch.session.ClientAddr, "rewrite", err)
		return nil, err
	}

	// Debug SQL logging if enabled
	if ch.handler.debugSQL {
		wasRewritten := query != rewrittenSQL
		ch.handler.logger.Info("SQL Debug",
			zap.String("mysql", query),
			zap.String("pg", rewrittenSQL),
			zap.Bool("rewritten", wasRewritten))
	}

	// Check if this is a DDL statement (CREATE, DROP, ALTER, etc.) or DML with no result set
	upperQuery := strings.ToUpper(strings.TrimSpace(query))
	isDDL := strings.HasPrefix(upperQuery, "CREATE") ||
		strings.HasPrefix(upperQuery, "DROP") ||
		strings.HasPrefix(upperQuery, "ALTER") ||
		strings.HasPrefix(upperQuery, "TRUNCATE") ||
		strings.HasPrefix(upperQuery, "DELETE") ||
		strings.HasPrefix(upperQuery, "UPDATE") ||
		strings.HasPrefix(upperQuery, "INSERT")

	if isDDL {
		var lastInsertID uint64
		var rowsAffected int64

		// Special handling for INSERT to get last insert ID
		if strings.HasPrefix(upperQuery, "INSERT") {
			// Check if this table has an AUTO_INCREMENT column
			tableName := extractInsertTableName(query)
			autoIncrColumn := ch.session.GetAutoIncrementColumn(tableName)

			if autoIncrColumn != "" && !strings.Contains(strings.ToUpper(rewrittenSQL), "RETURNING") {
				// Table has AUTO_INCREMENT, use RETURNING to get the inserted ID
				returningSQL := rewrittenSQL + buildReturningClause(autoIncrColumn)
				rows, err := ch.pgConn.Query(ctx, returningSQL)
				if err != nil {
					ch.handler.metrics.IncErrors("query")
					errorCode, errorMsg := ch.handler.errorMapper.MapError(err)
					ch.handler.logger.LogQuery(ch.session.ID, ch.session.User, ch.session.ClientAddr, query, time.Since(startTime).Seconds(), 0, err)
					return nil, mysql.NewError(errorCode, errorMsg)
				}
				defer rows.Close()
				// Count RETURNING rows to report the TRUE affected count:
				// multi-row VALUES inserts affect N rows, and clients use
				// the OK packet's affected_rows for batch verification.
				// (Previously hardcoded to 1 regardless of inserted rows.)
				returnedRows := int64(0)
				for rows.Next() {
					returnedRows++
					if returnedRows == 1 {
						var id int64
						if err := rows.Scan(&id); err == nil {
							lastInsertID = uint64(id)
						} else {
							// Previously swallowed: a scan failure silently left
							// insert_id 0 in the OK packet, breaking Connector/J
							// getGeneratedKeys (nacos "insert config_info fail").
							ch.handler.logger.Warn("RETURNING id scan failed",
								zap.String("table", tableName),
								zap.Error(err))
						}
					}
				}
				if returnedRows == 0 {
					ch.handler.logger.Warn("INSERT RETURNING produced no rows",
						zap.String("table", tableName))
				}
				rowsAffected = returnedRows
				if err := rows.Err(); err != nil {
					ch.handler.metrics.IncErrors("query")
					errorCode, errorMsg := ch.handler.errorMapper.MapError(err)
					return nil, mysql.NewError(errorCode, errorMsg)
				}
			} else {
				// Table doesn't have AUTO_INCREMENT or already has RETURNING, just execute
				cmdTag, err := ch.pgConn.Exec(ctx, rewrittenSQL)
				if err != nil {
					ch.handler.metrics.IncErrors("query")
					errorCode, errorMsg := ch.handler.errorMapper.MapError(err)
					ch.handler.logger.LogQuery(ch.session.ID, ch.session.User, ch.session.ClientAddr, query, time.Since(startTime).Seconds(), 0, err)
					return nil, mysql.NewError(errorCode, errorMsg)
				}
				rowsAffected = cmdTag.RowsAffected()
			}

			// Observability: the OK packet's insert_id is what Connector/J
			// getGeneratedKeys consumes (nacos publish depends on it).
			ch.handler.logger.Info("INSERT auto-increment resolved",
				zap.String("table", tableName),
				zap.String("auto_incr_column", autoIncrColumn),
				zap.Uint64("insert_id", lastInsertID))
		} else {
			// Use Exec for non-INSERT DDL/DML statements
			cmdTag, err := ch.pgConn.Exec(ctx, rewrittenSQL)
			if err != nil {
				ch.handler.metrics.IncErrors("query")
				errorCode, errorMsg := ch.handler.errorMapper.MapError(err)
				ch.handler.logger.LogQuery(ch.session.ID, ch.session.User, ch.session.ClientAddr, query, time.Since(startTime).Seconds(), 0, err)
				return nil, mysql.NewError(errorCode, errorMsg)
			}
			rowsAffected = cmdTag.RowsAffected()

			// Handle DDL statements: invalidate schema cache
			if strings.HasPrefix(upperQuery, "CREATE TABLE") {
				tableName := extractCreateTableName(query)

				// Invalidate cache for the new table (it will be refreshed on first INSERT)
				schema.GetGlobalCache().InvalidateTable(ch.session.CacheSchemaName(), tableName)

				// Also mark in session for backward compatibility
				columnName := extractAutoIncrementColumn(query)
				if tableName != "" && columnName != "" {
					ch.session.MarkTableHasAutoIncrement(tableName, columnName)
				}
				ch.invalidateIdentifierCache()
			} else if strings.HasPrefix(upperQuery, "ALTER TABLE") {
				// ALTER TABLE may change AUTO_INCREMENT columns
				tableName := extractAlterTableName(query)
				if tableName != "" {
					schema.GetGlobalCache().InvalidateTable(ch.session.CacheSchemaName(), tableName)
				}
				ch.invalidateIdentifierCache()
			} else if strings.HasPrefix(upperQuery, "DROP TABLE") {
				// DROP TABLE removes the table
				tableName := extractDropTableName(query)
				if tableName != "" {
					schema.GetGlobalCache().InvalidateTable(ch.session.CacheSchemaName(), tableName)
				}
				ch.invalidateIdentifierCache()
			}
		}

		// Note: Additional DDL statements are no longer needed with AST rewriter

		duration := time.Since(startTime).Seconds()
		ch.handler.metrics.ObserveQueryDuration(duration)
		ch.handler.logger.LogQuery(ch.session.ID, ch.session.User, ch.session.ClientAddr, query, duration, rowsAffected, nil)

		return &mysql.Result{
			Status:       0,
			InsertId:     lastInsertID,
			AffectedRows: uint64(rowsAffected),
		}, nil
	}

	// Use Query for SELECT statements
	rows, err := ch.pgConn.Query(ctx, rewrittenSQL)
	if err != nil {
		ch.handler.metrics.IncErrors("query")
		errorCode, errorMsg := ch.handler.errorMapper.MapError(err)
		ch.handler.logger.LogQuery(ch.session.ID, ch.session.User, ch.session.ClientAddr, query, time.Since(startTime).Seconds(), 0, err)
		return nil, mysql.NewError(errorCode, errorMsg)
	}
	defer rows.Close()

	// Use Text Protocol for regular queries
	result, err := ch.buildMySQLResult(rows, false)
	if err != nil {
		ch.handler.metrics.IncErrors("result_conversion")
		return nil, err
	}

	duration := time.Since(startTime).Seconds()
	ch.handler.metrics.ObserveQueryDuration(duration)

	rowCount := int64(0)
	if result.Resultset != nil {
		// Use RowDatas length, not Values, because BuildSimpleResultset doesn't populate Values
		rowCount = int64(len(result.Resultset.RowDatas))
	}
	ch.handler.logger.LogQuery(ch.session.ID, ch.session.User, ch.session.ClientAddr, query, duration, rowCount, nil)

	return result, nil
}

func (ch *ConnectionHandler) HandleFieldList(table string, wildcard string) ([]*mysql.Field, error) {
	ctx := context.Background()

	if err := ch.ensurePGConn(ctx); err != nil {
		return nil, err
	}

	query := fmt.Sprintf(`
		SELECT column_name, data_type, character_maximum_length
		FROM information_schema.columns
		WHERE table_schema = current_schema()
		  AND table_name = '%s'
		ORDER BY ordinal_position
	`, table)

	rows, err := ch.pgConn.Query(ctx, query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var fields []*mysql.Field
	for rows.Next() {
		var colName, dataType string
		var maxLength *int32

		if err := rows.Scan(&colName, &dataType, &maxLength); err != nil {
			return nil, err
		}

		length := uint32(255)
		if maxLength != nil {
			length = uint32(*maxLength)
		}

		field := ch.handler.typeMapper.BuildMySQLFieldPacket(colName, 0, length)
		fields = append(fields, field)
	}

	return fields, nil
}

func (ch *ConnectionHandler) HandleStmtPrepare(query string) (int, int, interface{}, error) {
	ctx := context.Background()

	// Same comment-prefix stripping as HandleQuery: statement-type dispatch
	// on execution (IsInformationSchemaQuery, isDML, ...) is prefix-based.
	query = mapper.StripLeadingComments(query)

	if err := ch.ensurePGConn(ctx); err != nil {
		return 0, 0, nil, err
	}

	rewrittenSQL, paramCount, err := ch.handler.rewriter.RewritePrepared(
		sqlrewrite.WithDatabase(ctx, ch.currentDatabase()), query)
	if err != nil {
		return 0, 0, nil, err
	}

	// Strip `<current-db>.` qualifiers (see HandleQuery): prepared
	// statements carry the same MySQL db.table form.
	rewrittenSQL = mapper.StripCurrentDatabasePrefix(rewrittenSQL, ch.session.Database)

	stmtID := uint32(ch.session.GetPreparedStatementCount() + 1)

	// Determine column count by detecting query type
	// For SELECT queries, we return a non-zero columnCount as a signal
	// The actual column metadata will be determined during execution
	columnCount := 0

	// Detect if this is a query that returns results
	trimmedUpper := strings.TrimSpace(strings.ToUpper(rewrittenSQL))
	if strings.HasPrefix(trimmedUpper, "SELECT") ||
		strings.HasPrefix(trimmedUpper, "WITH") ||
		strings.HasPrefix(trimmedUpper, "SHOW") ||
		strings.HasPrefix(trimmedUpper, "EXPLAIN") ||
		strings.HasPrefix(trimmedUpper, "DESCRIBE") ||
		strings.HasPrefix(trimmedUpper, "DESC") {
		// Use 1 as a placeholder - go-mysql will send placeholder column metadata
		// The actual columns will be sent during EXECUTE
		columnCount = 1
	}

	stmt := &session.PreparedStatement{
		ID:          stmtID,
		SQL:         rewrittenSQL,
		OriginalSQL: query,
		PGName:      "", // Not using named prepared statements
		ParamCount:  paramCount,
	}

	ch.session.AddPreparedStatement(stmt)

	return paramCount, columnCount, stmtID, nil
}

func (ch *ConnectionHandler) HandleStmtExecute(data interface{}, query string, args []interface{}) (*mysql.Result, error) {
	stmtID, ok := data.(uint32)
	if !ok {
		return nil, mysql.NewError(mysql.ER_UNKNOWN_ERROR, "invalid statement ID type")
	}

	stmt, ok := ch.session.GetPreparedStatement(stmtID)
	if !ok {
		return nil, mysql.NewError(mysql.ER_UNKNOWN_STMT_HANDLER, "Unknown prepared statement")
	}

	ctx := context.Background()

	if err := ch.ensurePGConn(ctx); err != nil {
		return nil, err
	}

	// Emulate information_schema queries prepared by clients (see
	// pkg/mapper/infoschema.go): prepared metadata queries must not reach
	// PostgreSQL either.
	if mapper.IsInformationSchemaQuery(stmt.OriginalSQL) {
		return ch.handleInformationSchemaCommand(ctx, stmt.OriginalSQL, time.Now())
	}

	// Prepared SELECT DATABASE()/SCHEMA() is answered from session state
	// (see HandleQuery for the text-protocol path).
	if _, _, ok := mapper.ParseSelectDatabaseQuery(stmt.OriginalSQL); ok {
		return ch.handleSelectDatabase(ctx, stmt.OriginalSQL, time.Now())
	}

	// Check if this is a DML statement that doesn't return rows
	upperQuery := strings.ToUpper(strings.TrimSpace(stmt.OriginalSQL))
	isDML := strings.HasPrefix(upperQuery, "INSERT") ||
		strings.HasPrefix(upperQuery, "UPDATE") ||
		strings.HasPrefix(upperQuery, "DELETE")

	// Convert MySQL-encoded parameters to PostgreSQL-compatible format
	// MySQL client may send time.Time as binary-encoded bytes, but PostgreSQL expects strings
	convertedArgs := make([]interface{}, len(args))
	for i, arg := range args {
		switch v := arg.(type) {
		case time.Time:
			// Convert time.Time to string format for PostgreSQL
			// Use format compatible with PostgreSQL's timestamp/date parsing
			convertedArgs[i] = v.Format("2006-01-02 15:04:05")
		case []byte:
			// MySQL might send dates/timestamps as byte arrays
			// Try to convert to string for PostgreSQL
			convertedArgs[i] = string(v)
		default:
			convertedArgs[i] = arg
		}
	}

	startTime := time.Now()

	if isDML {
		var lastInsertID uint64
		var rowsAffected int64

		// Special handling for INSERT to get last insert ID
		if strings.HasPrefix(upperQuery, "INSERT") {
			// Check if this table has an AUTO_INCREMENT column
			tableName := extractInsertTableName(stmt.OriginalSQL)
			autoIncrColumn := ch.session.GetAutoIncrementColumn(tableName)

			// MySQL semantics: a NULL parameter bound to an AUTO_INCREMENT
			// column means "generate the value". PostgreSQL takes the
			// explicit NULL literally and fails with 23502, bypassing the
			// column's nextval() default. Drop the (column, placeholder)
			// pair so the default fires.
			stmtSQL := stmt.SQL
			if stripped, newArgs, changed := StripAutoIncrementNullParam(stmt.SQL, convertedArgs, autoIncrColumn); changed {
				stmtSQL = stripped
				convertedArgs = newArgs
			}

			if autoIncrColumn != "" && !strings.Contains(strings.ToUpper(stmtSQL), "RETURNING") {
				// Table has AUTO_INCREMENT, use RETURNING to get the inserted ID
				returningSQL := stmtSQL + buildReturningClause(autoIncrColumn)
				rows, err := ch.pgConn.Query(ctx, returningSQL, convertedArgs...)
				if err != nil {
					errorCode, errorMsg := ch.handler.errorMapper.MapError(err)
					return nil, mysql.NewError(errorCode, errorMsg)
				}
				defer rows.Close()
				// Count RETURNING rows to report the TRUE affected count
				// (multi-row inserts affect N rows; previously hardcoded 1).
				returnedRows := int64(0)
				for rows.Next() {
					returnedRows++
					if returnedRows == 1 {
						var id int64
						if err := rows.Scan(&id); err == nil {
							lastInsertID = uint64(id)
						} else {
							// Previously swallowed: a scan failure silently left
							// insert_id 0 in the OK packet, breaking Connector/J
							// getGeneratedKeys.
							ch.handler.logger.Warn("RETURNING id scan failed",
								zap.String("table", tableName),
								zap.Error(err))
						}
					}
				}
				if returnedRows == 0 {
					ch.handler.logger.Warn("INSERT RETURNING produced no rows",
						zap.String("table", tableName))
				}
				rowsAffected = returnedRows
				if err := rows.Err(); err != nil {
					errorCode, errorMsg := ch.handler.errorMapper.MapError(err)
					return nil, mysql.NewError(errorCode, errorMsg)
				}
			} else {
				// Table doesn't have AUTO_INCREMENT or already has RETURNING, just execute
				cmdTag, err := ch.pgConn.Exec(ctx, stmtSQL, convertedArgs...)
				if err != nil {
					errorCode, errorMsg := ch.handler.errorMapper.MapError(err)
					return nil, mysql.NewError(errorCode, errorMsg)
				}
				rowsAffected = cmdTag.RowsAffected()
			}

			// Observability: the OK packet's insert_id is what Connector/J
			// getGeneratedKeys consumes (nacos publish depends on it).
			ch.handler.logger.Info("INSERT auto-increment resolved",
				zap.String("table", tableName),
				zap.String("auto_incr_column", autoIncrColumn),
				zap.Uint64("insert_id", lastInsertID))
		} else {
			// Execute non-INSERT DML statements normally
			cmdTag, err := ch.pgConn.Exec(ctx, stmt.SQL, convertedArgs...)
			if err != nil {
				errorCode, errorMsg := ch.handler.errorMapper.MapError(err)
				return nil, mysql.NewError(errorCode, errorMsg)
			}
			rowsAffected = cmdTag.RowsAffected()
		}

		duration := time.Since(startTime).Seconds()
		ch.handler.metrics.ObserveQueryDuration(duration)
		ch.handler.logger.LogQuery(ch.session.ID, ch.session.User, ch.session.ClientAddr,
			stmt.OriginalSQL, duration, rowsAffected, nil)

		return &mysql.Result{
			Status:       0,
			InsertId:     lastInsertID,
			AffectedRows: uint64(rowsAffected),
		}, nil
	}

	// Use Query for SELECT statements
	rows, err := ch.pgConn.Query(ctx, stmt.SQL, convertedArgs...)
	if err != nil {
		errorCode, errorMsg := ch.handler.errorMapper.MapError(err)
		return nil, mysql.NewError(errorCode, errorMsg)
	}
	defer rows.Close()

	// CRITICAL: Use Binary Protocol for PreparedStatement results
	result, err := ch.buildMySQLResult(rows, true)
	if err != nil {
		return nil, err
	}

	duration := time.Since(startTime).Seconds()
	ch.handler.metrics.ObserveQueryDuration(duration)

	rowCount := int64(0)
	if result.Resultset != nil {
		// Use RowDatas length, not Values, because BuildSimpleResultset doesn't populate Values
		rowCount = int64(len(result.Resultset.RowDatas))
	}
	ch.handler.logger.LogQuery(ch.session.ID, ch.session.User, ch.session.ClientAddr,
		stmt.OriginalSQL, duration, rowCount, nil)

	return result, nil
}

func (ch *ConnectionHandler) HandleStmtClose(data interface{}) error {
	stmtID, ok := data.(uint32)
	if !ok {
		return mysql.NewError(mysql.ER_UNKNOWN_ERROR, "invalid statement ID type")
	}

	_, ok = ch.session.GetPreparedStatement(stmtID)
	if !ok {
		return nil
	}

	// Since we're not using named prepared statements,
	// just remove from session tracking
	// pgx will handle cleanup automatically
	ch.session.RemovePreparedStatement(stmtID)
	return nil
}

func (ch *ConnectionHandler) HandleOtherCommand(cmd byte, data []byte) error {
	switch cmd {
	case mysql.COM_PING:
		return nil
	case mysql.COM_INIT_DB:
		return ch.switchDatabase(context.Background(), string(data))
	case mysql.COM_QUIT:
		return ch.Close()
	case mysql.COM_BINLOG_DUMP:
		return ch.handleBinlogDump(data)
	case mysql.COM_BINLOG_DUMP_GTID:
		return ch.handleBinlogDumpGTID(data)
	case mysql.COM_REGISTER_SLAVE:
		return ch.handleRegisterSlave(data)
	default:
		return mysql.NewError(mysql.ER_UNKNOWN_COM_ERROR, fmt.Sprintf("command %d not supported", cmd))
	}
}

// invalidateIdentifierCache drops the identifier-case catalog cache on
// DDL: newly created/renamed columns must be resolvable immediately, not
// after the cache TTL.
func (ch *ConnectionHandler) invalidateIdentifierCache() {
	if ch.handler.identCache != nil {
		ch.handler.identCache.Invalidate()
	}
}

// handleBinlogDump handles COM_BINLOG_DUMP command from MySQL replication clients
// Protocol: https://dev.mysql.com/doc/internals/en/com-binlog-dump.html
// Format: [4 bytes pos][2 bytes flags][4 bytes server-id][string filename]
func (ch *ConnectionHandler) handleBinlogDump(data []byte) error {
	if ch.handler.replServer == nil {
		return mysql.NewError(mysql.ER_MASTER_FATAL_ERROR_READING_BINLOG, "binlog replication not enabled")
	}

	if len(data) < 10 {
		return mysql.NewError(mysql.ER_MALFORMED_PACKET, "invalid COM_BINLOG_DUMP packet")
	}

	// Parse COM_BINLOG_DUMP packet
	pos := binary.LittleEndian.Uint32(data[0:4])
	// flags := binary.LittleEndian.Uint16(data[4:6])  // Not used currently
	serverID := binary.LittleEndian.Uint32(data[6:10])
	filename := string(data[10:])

	ch.handler.logger.Info("COM_BINLOG_DUMP received",
		zap.Uint32("position", pos),
		zap.Uint32("server_id", serverID),
		zap.String("filename", filename))

	// Create mysql.Position for the replication server
	position := mysql.Position{
		Name: filename,
		Pos:  pos,
	}

	// Delegate to replication server
	// This is a blocking call that streams events to the client
	return ch.handler.replServer.HandleBinlogDump(ch.conn, serverID, position)
}

// handleBinlogDumpGTID handles COM_BINLOG_DUMP_GTID command
// Protocol: https://dev.mysql.com/doc/internals/en/com-binlog-dump-gtid.html
func (ch *ConnectionHandler) handleBinlogDumpGTID(data []byte) error {
	if ch.handler.replServer == nil {
		return mysql.NewError(mysql.ER_MASTER_FATAL_ERROR_READING_BINLOG, "binlog replication not enabled")
	}

	// For now, we don't support GTID-based replication
	// Just return an error asking client to use file-based replication
	ch.handler.logger.Warn("COM_BINLOG_DUMP_GTID not supported, use file-based replication")
	return mysql.NewError(mysql.ER_MASTER_FATAL_ERROR_READING_BINLOG,
		"GTID-based replication not supported, please use file-based replication")
}

// handleRegisterSlave handles COM_REGISTER_SLAVE command
// This is sent by MySQL slaves before they start replication
func (ch *ConnectionHandler) handleRegisterSlave(data []byte) error {
	if ch.handler.replServer == nil {
		return mysql.NewError(mysql.ER_MASTER_FATAL_ERROR_READING_BINLOG, "binlog replication not enabled")
	}

	// Parse server ID from the packet (first 4 bytes)
	if len(data) < 4 {
		return mysql.NewError(mysql.ER_MALFORMED_PACKET, "invalid COM_REGISTER_SLAVE packet")
	}

	serverID := binary.LittleEndian.Uint32(data[0:4])
	ch.handler.logger.Info("COM_REGISTER_SLAVE received", zap.Uint32("server_id", serverID))

	// Just acknowledge the registration
	// The actual replication will start when COM_BINLOG_DUMP is received
	return nil
}

// Close releases the session's resources exactly once. COM_QUIT invokes it
// from HandleOtherCommand, and the accept loop defers it for clients that
// vanish without COM_QUIT (crash, container kill, TCP reset). That second
// path previously never ran, leaking the dedicated PostgreSQL connection —
// crash-restart loops exhaust the server with 53300 "too many clients"
// (observed with Azkaban).
func (ch *ConnectionHandler) Close() error {
	ch.closeOnce.Do(func() {
		ch.handler.metrics.DecActiveConnections()
		ch.handler.sessionMgr.RemoveSession(ch.session.ID)

		if ch.pgConn != nil {
			ch.handler.pgPool.ReleaseForSession(ch.session.ID)
		}
	})

	return nil
}

func (ch *ConnectionHandler) buildMySQLResult(rows pgx.Rows, binary bool) (*mysql.Result, error) {
	fieldDescs := rows.FieldDescriptions()

	// Build field names
	names := make([]string, len(fieldDescs))
	for i, fd := range fieldDescs {
		names[i] = string(fd.Name)
	}

	// Collect all rows with minimal conversion
	// BuildSimpleResultset expects native types (int, float64, string, []byte, nil)
	values := make([][]interface{}, 0)
	rowNum := 0
	for rows.Next() {
		rowValues, err := rows.Values()
		if err != nil {
			return nil, err
		}

		row := make([]interface{}, len(rowValues))
		for i, v := range rowValues {
			if v == nil {
				row[i] = nil
				continue
			}

			// Convert PostgreSQL types to Go types that BuildSimpleTextResultset understands
			switch val := v.(type) {
			case int8, int16, int32, int64, int:
				row[i] = val
			case uint8, uint16, uint32, uint64, uint:
				row[i] = val
			case float32:
				row[i] = val
			case float64:
				row[i] = val
			case string:
				// Check if this is a timestamp string in ISO 8601 or other timestamp formats
				// pgx with Simple Query Protocol may return timestamps as strings
				// Try RFC3339 (e.g., "2024-12-25T23:30:45Z") — carries a real
				// offset (timestamptz), so render in local time like MySQL's
				// session display.
				if parsedTime, err := time.Parse(time.RFC3339, val); err == nil {
					row[i] = parsedTime.In(time.Local).Format("2006-01-02 15:04:05")
				} else if parsedTime, err := time.Parse("2006-01-02T15:04:05", val); err == nil {
					// Bare ISO 8601 (timestamp without time zone): the wall
					// clock IS the stored value — render as-is; converting to
					// local would shift it by the local offset.
					row[i] = parsedTime.Format("2006-01-02 15:04:05")
				} else {
					row[i] = val
				}
			case []byte:
				row[i] = val
			case time.Time:
				// FormatTextValue doesn't support time.Time, so convert to
				// a string. `timestamp without time zone` (OID 1114) must
				// render exactly as stored: pgx decodes it as a UTC-located
				// time whose wall clock IS the stored value, so .In(time.Local)
				// shifts it by the local offset (+8h was observed vs the
				// source MySQL row). Timezone-aware types (timestamptz, OID
				// 1184) keep the local rendering, matching MySQL's
				// session-timezone display behavior.
				if i < len(fieldDescs) && fieldDescs[i].DataTypeOID == 1114 {
					row[i] = val.Format("2006-01-02 15:04:05")
				} else {
					row[i] = val.In(time.Local).Format("2006-01-02 15:04:05")
				}
			case bool:
				// Convert bool to int for MySQL
				if val {
					row[i] = int64(1)
				} else {
					row[i] = int64(0)
				}
			case pgtype.Numeric:
				// CRITICAL FIX for "busy buffer" error:
				// BuildSimpleTextResultset's FormatTextValue() only accepts:
				// int8-64, uint8-64, float32/64, []byte, string, nil
				// pgtype.Numeric is NOT supported, so we MUST convert to string first
				if !val.Valid {
					row[i] = nil
				} else {
					// Convert using MarshalJSON which returns proper decimal string
					// e.g., {Int: 9999, Exp: -2} -> "99.99"
					if jsonBytes, err := val.MarshalJSON(); err == nil {
						// MarshalJSON returns string representation of the number
						row[i] = string(jsonBytes)
					} else {
						// Fallback: use Int.String()
						row[i] = val.Int.String()
					}
				}
			case pgtype.Time:
				// Convert pgtype.Time to MySQL TIME format "HH:MM:SS"
				// BuildSimpleTextResultset will format as string
				// Field metadata will indicate MYSQL_TYPE_TIME so client can parse properly
				if !val.Valid {
					row[i] = nil
				} else {
					// Microseconds to HH:MM:SS
					totalSeconds := val.Microseconds / 1000000
					hours := totalSeconds / 3600
					minutes := (totalSeconds % 3600) / 60
					seconds := totalSeconds % 60
					row[i] = fmt.Sprintf("%02d:%02d:%02d", hours, minutes, seconds)
				}
			case pgtype.Interval:
				// TIMEDIFF and other interval-producing expressions must
				// reach the client as MySQL TIME strings. MySql.Data's
				// Driver.GetTimeZoneOffset int.Parse()es this on every
				// physical connect; the previous default-branch
				// Sprintf("%v") sent the struct literal
				// "{28800000000 0 0}" and crashed it with FormatException
				// (observed in TD.Merchants Login).
				if !val.Valid {
					row[i] = nil
				} else {
					row[i] = formatInterval(val)
				}
			default:
				// For any other types, convert to string
				// This ensures BuildSimpleTextResultset won't encounter unsupported types
				// Check if it's a time.Time that wasn't caught above (e.g., from default case)
				if t, ok := val.(time.Time); ok {
					// Format as MySQL datetime string in local timezone
					row[i] = t.In(time.Local).Format("2006-01-02 15:04:05")
				} else {
					row[i] = fmt.Sprintf("%v", val)
				}
			}
		}

		values = append(values, row)
		rowNum++
	}

	if err := rows.Err(); err != nil {
		return nil, err
	}

	// Use BuildSimpleResultset with binary parameter
	// binary=true: Binary Protocol (for PreparedStatements)
	// binary=false: Text Protocol (for regular queries)
	resultset, err := mysql.BuildSimpleResultset(names, values, binary)
	if err != nil {
		return nil, err
	}

	// Fix: BuildSimpleResultset doesn't populate FieldNames map or set correct types for DECIMAL
	// Manually fill these in using PostgreSQL FieldDescriptions

	// Initialize FieldNames map if it's nil
	if resultset.FieldNames == nil {
		resultset.FieldNames = make(map[string]int, len(fieldDescs))
	}

	// Map PostgreSQL OIDs to MySQL types
	// Key OIDs:
	// 17 = BYTEA (MySQL BINARY/VARBINARY/BLOB)
	// 1700 = NUMERIC/DECIMAL
	// 1114 = TIMESTAMP, 1184 = TIMESTAMPTZ
	// 1082 = DATE
	// 1083 = TIME, 1266 = TIMETZ
	for i, fd := range fieldDescs {
		// Populate FieldNames map
		resultset.FieldNames[string(fd.Name)] = i

		// Override field types based on PostgreSQL OID
		switch fd.DataTypeOID {
		case 17: // BYTEA
			// CRITICAL FIX: BuildSimpleTextResultset infers []byte as
			// MYSQL_TYPE_VAR_STRING with charset 33 (UTF-8), so raw binary
			// values (e.g. a BINARY(16) UUID stored as bytea) reach GUI
			// clients as UTF-8 mojibake. Real MySQL serves BINARY/BLOB
			// columns with binary charset 63; clients then render hex.
			resultset.Fields[i].Type = mysql.MYSQL_TYPE_BLOB
			resultset.Fields[i].Charset = 63 // binary
			resultset.Fields[i].Flag |= mysql.BINARY_FLAG

		case 1700: // NUMERIC/DECIMAL
			// BuildSimpleTextResultset inferred this as MYSQL_TYPE_VAR_STRING (from string value)
			// But MySQL clients expect MYSQL_TYPE_NEWDECIMAL for decimal columns
			resultset.Fields[i].Type = mysql.MYSQL_TYPE_NEWDECIMAL
			resultset.Fields[i].Charset = 63 // binary charset for numeric types
			resultset.Fields[i].Flag = mysql.BINARY_FLAG | mysql.NOT_NULL_FLAG

			// Parse TypeModifier to extract precision and scale
			// TypeModifier format: ((precision << 16) | scale) + 4
			if fd.TypeModifier > 0 {
				typemod := fd.TypeModifier - 4
				precision := typemod >> 16
				scale := typemod & 0xFFFF

				// MySQL ColumnLength = precision + 1 (for decimal point) if scale > 0
				// or just precision if scale = 0
				if scale > 0 {
					resultset.Fields[i].ColumnLength = uint32(precision + 1) // +1 for decimal point
				} else {
					resultset.Fields[i].ColumnLength = uint32(precision)
				}
				resultset.Fields[i].Decimal = uint8(scale)
			} else {
				// Default DECIMAL precision
				resultset.Fields[i].ColumnLength = 66 // 65 + 1 for decimal point
				resultset.Fields[i].Decimal = 0
			}

		case 1114, 1184: // TIMESTAMP, TIMESTAMPTZ
			// CRITICAL FIX: Must set correct MySQL field type for date/time parsing
			// MySQL driver's readRow() only parses datetime strings when fieldType matches:
			// fieldTypeTimestamp(7), fieldTypeDateTime(12), fieldTypeDate(10), fieldTypeNewDate(14)
			// If we keep VARCHAR(253), driver returns []byte instead of time.Time
			// Text protocol can send datetime as strings with DATETIME field type
			resultset.Fields[i].Type = mysql.MYSQL_TYPE_DATETIME
			// Keep Charset = 33 (UTF-8) as set by BuildSimpleResultset for time.Time
			// DO NOT override to 63 (binary) - that prevents MySQL client from parsing datetime strings
			resultset.Fields[i].ColumnLength = 19 // "YYYY-MM-DD HH:MM:SS"

		case 1082: // DATE
			// CRITICAL FIX: Must set MYSQL_TYPE_DATE for proper parsing
			// Text protocol can send date as strings with DATE field type
			resultset.Fields[i].Type = mysql.MYSQL_TYPE_DATE
			// Keep Charset = 33 (UTF-8) as set by BuildSimpleResultset for time.Time
			// DO NOT override to 63 (binary) - that prevents MySQL client from parsing date strings
			resultset.Fields[i].ColumnLength = 10 // "YYYY-MM-DD"

		case 1083, 1266: // TIME, TIMETZ
			// CRITICAL FIX: Must set MYSQL_TYPE_TIME for proper TIME parsing
			// Text protocol can send time as strings with TIME field type
			resultset.Fields[i].Type = mysql.MYSQL_TYPE_TIME
			// Keep Charset = 33 (UTF-8) as set by BuildSimpleResultset for string values
			// DO NOT override to 63 (binary) - that prevents MySQL client from parsing time strings
			resultset.Fields[i].ColumnLength = 8 // "HH:MM:SS"

		case 1186: // INTERVAL (TIMEDIFF results)
			// TIMEDIFF() rewrites produce intervals; the value is rendered
			// as a MySQL TIME string (see formatInterval), so the field
			// metadata must agree (MySql.Data GetTimeZoneOffset parses it).
			resultset.Fields[i].Type = mysql.MYSQL_TYPE_TIME
			resultset.Fields[i].ColumnLength = 10 // "[-]HH:MM:SS"
		}
	}

	result := &mysql.Result{
		Status:    0,
		Resultset: resultset,
	}

	return result, nil
}

// handleShowCommand executes a SHOW command via the emulator. It logs the
// query and result: SHOW traffic was previously invisible in the proxy
// logs, hiding the connection-setup queries of MySql.Data 8.x (its
// LoadCharacterSets runs SHOW CHARACTER SET / SHOW COLLATION; the driver
// crashed parsing the response while the logs showed nothing between the
// TIMEDIFF probe and the connection death).
func (ch *ConnectionHandler) handleShowCommand(ctx context.Context, query string, startTime time.Time) (*mysql.Result, error) {
	rows, err := ch.handler.showEmulator.HandleShowCommand(ctx, ch.pgConn, query)
	if err != nil {
		ch.handler.logger.LogError(ch.session.ID, ch.session.User, ch.session.ClientAddr, "show", err)
		return nil, err
	}
	defer rows.Close()

	// Use Text Protocol for SHOW commands
	result, err := ch.buildMySQLResult(rows, false)
	if err != nil {
		return nil, err
	}

	rowCount := int64(0)
	if result.Resultset != nil {
		rowCount = int64(len(result.Resultset.RowDatas))
	}
	ch.handler.logger.LogQuery(ch.session.ID, ch.session.User, ch.session.ClientAddr,
		query, time.Since(startTime).Seconds(), rowCount, nil)
	return result, nil
}

// handleShowTablesCommand executes SHOW [FULL] TABLES / SHOW TABLE STATUS,
// resolving a FROM/IN name that may refer to another cluster database.
// Cross-database listings run on a temporary connection so the session's
// own connection and search_path stay untouched (MySQL semantics: SHOW
// TABLES FROM x does not switch the current database).
func (ch *ConnectionHandler) handleShowTablesCommand(ctx context.Context, query string, startTime time.Time) (*mysql.Result, error) {
	conn := ch.pgConn
	mysqlDB := ch.session.Database
	pgSchema := ""

	if from := mapper.ExtractShowTablesFromParam(query); from != "" {
		db, schema, ok := ch.resolveDatabaseTarget(ctx, from)
		if !ok {
			return nil, mysql.NewError(mysql.ER_BAD_DB_ERROR, fmt.Sprintf("Unknown database '%s'", from))
		}
		pgSchema = schema
		if db != ch.pgDatabase {
			tmp, err := ch.handler.pgPool.ConnectTemporary(ctx, db)
			if err != nil {
				return nil, mysql.NewError(mysql.ER_UNKNOWN_ERROR, err.Error())
			}
			defer tmp.Close(ctx)
			if _, err := tmp.Exec(ctx, mapper.BuildUseSearchPathSQL(schema)); err != nil {
				return nil, mysql.NewError(mysql.ER_UNKNOWN_ERROR, err.Error())
			}
			conn = tmp
		}
	}

	var (
		rows pgx.Rows
		err  error
	)
	if mapper.IsShowTableStatusQuery(query) {
		rows, err = ch.handler.showEmulator.HandleShowTableStatus(ctx, conn, query)
	} else {
		rows, err = ch.handler.showEmulator.HandleShowTables(ctx, conn, query, mysqlDB, pgSchema)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	// Use Text Protocol, matching SHOW emulation.
	result, err := ch.buildMySQLResult(rows, false)
	if err != nil {
		return nil, err
	}

	rowCount := int64(0)
	if result.Resultset != nil {
		rowCount = int64(len(result.Resultset.RowDatas))
	}
	ch.handler.logger.LogQuery(ch.session.ID, ch.session.User, ch.session.ClientAddr,
		query, time.Since(startTime).Seconds(), rowCount, nil)
	return result, nil
}

// handleInformationSchemaCommand emulates MySQL information_schema queries
// (see pkg/mapper/infoschema.go). The original query is never forwarded to
// PostgreSQL: MySQL-only relations such as ENGINES do not exist there and
// would reach the client as error 1146.
func (ch *ConnectionHandler) handleInformationSchemaCommand(ctx context.Context, query string, startTime time.Time) (*mysql.Result, error) {
	conn := ch.pgConn

	// The client filters metadata by its MySQL database name (e.g.
	// TABLE_SCHEMA='td_merchant'), which may denote another cluster
	// database. Resolve it, rewrite the filter to the PG schema name, and
	// run cross-database queries on a temporary connection. SCHEMATA is
	// exempt: it lists cluster databases, pg_database is visible from any
	// connection, and its filter already carries the database name.
	if mapper.InfoSchemaTableName(query) != "SCHEMATA" {
		if v, found := mapper.ExtractInfoSchemaSchemaFilterValue(query); found && v != "" {
			if db, schema, ok := ch.resolveDatabaseTarget(ctx, v); ok {
				if rewritten, changed := mapper.NormalizeInfoSchemaSchemaFilter(query, schema); changed {
					query = rewritten
				}
				if db != ch.pgDatabase {
					tmp, err := ch.handler.pgPool.ConnectTemporary(ctx, db)
					if err != nil {
						return nil, mysql.NewError(mysql.ER_UNKNOWN_ERROR, err.Error())
					}
					defer tmp.Close(ctx)
					if _, err := tmp.Exec(ctx, mapper.BuildUseSearchPathSQL(schema)); err != nil {
						return nil, mysql.NewError(mysql.ER_UNKNOWN_ERROR, err.Error())
					}
					conn = tmp
				}
			}
			// Unresolvable names keep the query as-is: the emulation returns
			// an empty/filtered result rather than erroring.
		}
	}

	rows, handled, err := ch.handler.showEmulator.HandleInformationSchemaQuery(ctx, conn, query)
	if err != nil {
		ch.handler.metrics.IncErrors("information_schema")
		ch.handler.logger.LogError(ch.session.ID, ch.session.User, ch.session.ClientAddr, "information_schema", err)
		return nil, mysql.NewError(mysql.ER_UNKNOWN_ERROR, err.Error())
	}
	if !handled {
		// Unreachable when called behind IsInformationSchemaQuery; guard anyway.
		return nil, mysql.NewError(mysql.ER_UNKNOWN_ERROR, "unsupported information_schema query")
	}
	defer rows.Close()

	// Use Text Protocol, matching SHOW emulation.
	result, err := ch.buildMySQLResult(rows, false)
	if err != nil {
		return nil, err
	}

	rowCount := int64(0)
	if result.Resultset != nil {
		// Use RowDatas length, not Values, because BuildSimpleResultset
		// doesn't populate Values.
		rowCount = int64(len(result.Resultset.RowDatas))
	}
	ch.handler.logger.LogQuery(ch.session.ID, ch.session.User, ch.session.ClientAddr,
		query, time.Since(startTime).Seconds(), rowCount, nil)
	return result, nil
}

func (ch *ConnectionHandler) handleSetCommand(ctx context.Context, query string) (*mysql.Result, error) {
	// Use AST parser to extract variable assignments
	vars := ch.handler.stmtParser.ParseSet(query)
	if vars != nil {
		for _, v := range vars {
			// Handle SET GLOBAL: map to PostgreSQL ALTER SYSTEM SET + reload
			if v.IsGlobal {
				handled, err := mapper.HandleSetGlobal(ctx, ch.pgConn, v.Name, v.Value)
				if err != nil {
					ch.handler.logger.Error("SET GLOBAL failed",
						zap.String("var", v.Name),
						zap.String("value", v.Value),
						zap.Error(err))
					return nil, mysql.NewError(mysql.ER_UNKNOWN_ERROR, err.Error())
				}
				if handled {
					ch.handler.logger.Info("SET GLOBAL handled",
						zap.String("var", v.Name),
						zap.String("value", v.Value))
					continue
				}
				ch.handler.logger.Warn("SET GLOBAL unknown variable, ignored",
					zap.String("var", v.Name))
				continue
			}

			// Handle AUTOCOMMIT specially
			if strings.ToLower(v.Name) == "autocommit" {
				val := strings.ToUpper(v.Value)
				autocommit := val == "ON" || val == "1" || val == "TRUE"
				if err := ch.session.SetAutocommit(autocommit); err != nil {
					ch.handler.metrics.IncErrors("transaction")
					ch.handler.logger.LogError(ch.session.ID, ch.session.User, ch.session.ClientAddr, "set_autocommit", err)
					return nil, mysql.NewError(mysql.ER_UNKNOWN_ERROR, err.Error())
				}
				ch.session.SetSessionVar(v.Name, v.Value)
				continue
			}

			// Handle SET SESSION: try variable mapping first
			if v.IsSystem {
				handled, err := mapper.HandleSetSession(ctx, ch.pgConn, v.Name, v.Value)
				if err != nil {
					ch.handler.logger.Warn("SET SESSION mapped variable failed, storing locally",
						zap.String("var", v.Name),
						zap.Error(err))
				}
				if handled {
					ch.session.SetSessionVar(v.Name, v.Value)
					continue
				}
			}

			// Store as session/user variable
			ch.session.SetSessionVar(v.Name, v.Value)
		}

		return &mysql.Result{Status: 0}, nil
	}

	// AST parse failed, fall back to string-based handling
	sessionVars := make(map[string]interface{})
	if err := ch.handler.showEmulator.HandleSetCommand(ctx, query, sessionVars); err != nil {
		return nil, err
	}

	for k, v := range sessionVars {
		if strings.ToLower(k) == "autocommit" {
			autocommit := false
			switch val := v.(type) {
			case string:
				autocommit = (strings.ToUpper(val) == "ON" || val == "1" || strings.ToUpper(val) == "TRUE")
			case int:
				autocommit = (val != 0)
			case bool:
				autocommit = val
			}
			if err := ch.session.SetAutocommit(autocommit); err != nil {
				ch.handler.metrics.IncErrors("transaction")
				ch.handler.logger.LogError(ch.session.ID, ch.session.User, ch.session.ClientAddr, "set_autocommit", err)
				return nil, mysql.NewError(mysql.ER_UNKNOWN_ERROR, err.Error())
			}
		}
		ch.session.SetSessionVar(k, v)
	}

	return &mysql.Result{Status: 0}, nil
}

func (ch *ConnectionHandler) handleUseCommand(ctx context.Context, query string) (*mysql.Result, error) {
	// Extract database name from USE statement
	parts := strings.Fields(query)
	if len(parts) < 2 {
		return nil, fmt.Errorf("invalid USE command: %s", query)
	}
	dbName := strings.Trim(parts[1], "`\"';")

	if err := ch.switchDatabase(ctx, dbName); err != nil {
		return nil, err
	}

	return &mysql.Result{Status: 0}, nil
}

// switchDatabase implements MySQL USE semantics. The name resolves to a
// cluster database (defaulting to its public schema), a schema of the
// current database, or an explicit "db.schema" pair; unknown and internal
// system names are rejected with MySQL error 1049, like real MySQL.
func (ch *ConnectionHandler) switchDatabase(ctx context.Context, dbName string) error {
	if ch.session.InTransaction {
		return mysql.NewError(mysql.ER_UNKNOWN_ERROR, "cannot change database while transaction is active")
	}

	database, schema, ok := ch.resolveDatabaseTarget(ctx, dbName)
	if !ok {
		return mysql.NewError(mysql.ER_BAD_DB_ERROR, fmt.Sprintf("Unknown database '%s'", dbName))
	}

	if err := ch.switchConnectionTo(ctx, database, schema); err != nil {
		return mysql.NewError(mysql.ER_UNKNOWN_ERROR, err.Error())
	}
	ch.session.Database = dbName
	ch.searchPathSet = true
	return nil
}

// handleSelectDatabase answers SELECT DATABASE()/SCHEMA() from session
// state, never forwarding to PostgreSQL: its MySQL-compat layer answers
// with its own default (e.g. "def" on Vastbase), which GUI clients adopt
// as the current database.
func (ch *ConnectionHandler) handleSelectDatabase(ctx context.Context, query string, startTime time.Time) (*mysql.Result, error) {
	fn, alias, _ := mapper.ParseSelectDatabaseQuery(query)

	value := ch.session.Database
	if value == "" {
		var pgSchema string
		if err := ch.pgConn.QueryRow(ctx, "SELECT COALESCE(current_schema(), '')").Scan(&pgSchema); err != nil {
			return nil, mysql.NewError(mysql.ER_UNKNOWN_ERROR, err.Error())
		}
		value = pgSchema
	}

	columnName := alias
	if columnName == "" {
		columnName = fn + "()"
	}

	rs, err := mysql.BuildSimpleResultset([]string{columnName}, [][]interface{}{{value}}, false)
	if err != nil {
		return nil, err
	}

	ch.handler.logger.LogQuery(ch.session.ID, ch.session.User, ch.session.ClientAddr,
		query, time.Since(startTime).Seconds(), 1, nil)
	return &mysql.Result{Status: 0, Resultset: rs}, nil
}

// handleSelectVariable intercepts SELECT @@global.xxx / SELECT @@xxx queries
// and returns the mapped PostgreSQL value via the variable mapping table.
// Multi-variable connector handshake queries (SELECT @@a AS x, @@b AS y, ...)
// are answered from the mapping table up front: forwarding them to
// PostgreSQL fails with 42P01 (the @@session. qualifier parses as a table
// reference) and breaks every JDBC connection.
// Returns (result, true) if handled, (nil, false) if not a variable query.
func (ch *ConnectionHandler) handleSelectVariable(ctx context.Context, query string) (*mysql.Result, bool) {
	// @@IDENTITY (and its @@session.identity alias): NPoco's Insert
	// appends `SELECT @@IDENTITY AS NewID` after every insert to fetch
	// the auto-increment key. The value is per-session and dynamic, so
	// answer it by querying lastval() on the session connection — the PG
	// equivalent of MySQL's connection-scoped identity semantic. An
	// unmapped @@variable used to fall through to PostgreSQL, whose
	// parser died on the token (observed: `column "id" does not exist`,
	// TD.Config ModuleService.Get).
	//
	// This MUST run before the multi-variable list below: the generic
	// list parser also accepts `@@IDENTITY AS NewID` and used to answer
	// first, returning the registry's empty static value as NULL to the
	// client (observed: NewID came back null after every insert).
	varInfo := ch.handler.stmtParser.ParseSelectVariable(query)
	if varInfo != nil && strings.EqualFold(varInfo.VarName, "identity") {
		var id int64
		if err := ch.pgConn.QueryRow(ctx, "SELECT lastval()").Scan(&id); err != nil {
			// No lastval yet on this connection (nothing inserted):
			// MySQL answers 0 rather than erroring.
			id = 0
		}
		columnName := "@@identity"
		if varInfo.IsGlobal {
			columnName = "@@global.identity"
		}
		rs, err := mysql.BuildSimpleResultset(
			[]string{columnName},
			[][]interface{}{{id}},
			false,
		)
		if err != nil {
			return nil, false
		}
		return &mysql.Result{Status: 0, Resultset: rs}, true
	}

	// Multi-variable handshake queries (SELECT @@a AS x, @@b AS y, ...):
	// answered from the registry in one row. (Anything handled here must
	// not also carry a registry static value that would leak as NULL —
	// that is exactly how @@IDENTITY used to answer empty.)
	if items := mapper.ParseSelectVariableList(query); len(items) > 0 {
		return ch.answerSelectVariables(ctx, items)
	}

	if varInfo == nil {
		return nil, false // not a SELECT-@@variable shape at all
	}

	value, found, err := mapper.GetMySQLVarValue(ctx, ch.pgConn, varInfo.VarName)
	if !found {
		return nil, false // not a mapped variable, let normal SQL path handle it
	}
	if err != nil {
		ch.handler.logger.Warn("SELECT @@variable failed",
			zap.String("var", varInfo.VarName), zap.Error(err))
		return nil, false
	}

	// Build column name to match MySQL format
	columnName := "@@" + varInfo.VarName
	if varInfo.IsGlobal {
		columnName = "@@global." + varInfo.VarName
	}

	rs, err := mysql.BuildSimpleResultset(
		[]string{columnName},
		[][]interface{}{{value}},
		false,
	)
	if err != nil {
		return nil, false
	}

	return &mysql.Result{Status: 0, Resultset: rs}, true
}

// answerSelectVariables answers a multi-variable handshake query
// (SELECT @@a AS x, @@b AS y, ...) with one row from the variable mapping
// table. Unmapped variables answer "" so connectors degrade gracefully
// instead of failing the connection.
func (ch *ConnectionHandler) answerSelectVariables(ctx context.Context, items []mapper.SelectVariableItem) (*mysql.Result, bool) {
	names := make([]string, len(items))
	values := make([]interface{}, len(items))
	for i, it := range items {
		names[i] = it.Alias
		if names[i] == "" {
			names[i] = "@@" + it.Name
		}
		value, found, err := mapper.GetMySQLVarValue(ctx, ch.pgConn, it.Name)
		switch {
		case err != nil:
			ch.handler.logger.Warn("SELECT @@variable failed",
				zap.String("var", it.Name), zap.Error(err))
			value = ""
		case !found:
			value = ""
		}
		values[i] = value
	}

	rs, err := mysql.BuildSimpleResultset(names, [][]interface{}{values}, false)
	if err != nil {
		return nil, false
	}

	return &mysql.Result{Status: 0, Resultset: rs}, true
}

// isKillStatement checks if the query is a MySQL KILL command
func isKillStatement(query string) bool {
	upper := strings.ToUpper(strings.TrimSpace(query))
	return strings.HasPrefix(upper, "KILL ")
}

// isFlushStatement checks if the query is a MySQL FLUSH command
func isFlushStatement(query string) bool {
	upper := strings.ToUpper(strings.TrimSpace(query))
	return strings.HasPrefix(upper, "FLUSH ")
}

// isTablespaceStatement checks if the query is an ALTER TABLE ... DISCARD/IMPORT TABLESPACE
func isTablespaceStatement(query string) bool {
	upper := strings.ToUpper(strings.TrimSpace(query))
	return strings.Contains(upper, "DISCARD TABLESPACE") || strings.Contains(upper, "IMPORT TABLESPACE")
}

// isDatabaseStatement checks if the query is CREATE DATABASE or DROP DATABASE
func isDatabaseStatement(query string) bool {
	upper := strings.ToUpper(strings.TrimSpace(query))
	return strings.HasPrefix(upper, "CREATE DATABASE") || strings.HasPrefix(upper, "DROP DATABASE")
}

// handleDatabaseCommand converts MySQL CREATE/DROP DATABASE to PostgreSQL CREATE/DROP SCHEMA
// MySQL database = PostgreSQL schema (within the same PG database)
func (ch *ConnectionHandler) handleDatabaseCommand(ctx context.Context, query string, startTime time.Time) (*mysql.Result, error) {
	upper := strings.ToUpper(strings.TrimSpace(query))
	fields := strings.Fields(query)

	if strings.HasPrefix(upper, "CREATE DATABASE") {
		// CREATE DATABASE [IF NOT EXISTS] dbname
		idx := 2 // skip "CREATE DATABASE"
		ifNotExists := ""
		if idx+2 < len(fields) && strings.ToUpper(fields[idx]) == "IF" && strings.ToUpper(fields[idx+1]) == "NOT" && strings.ToUpper(fields[idx+2]) == "EXISTS" {
			ifNotExists = "IF NOT EXISTS "
			idx += 3
		}
		if idx >= len(fields) {
			return nil, mysql.NewError(mysql.ER_SYNTAX_ERROR, "missing database name in CREATE DATABASE")
		}
		dbName := strings.Trim(fields[idx], "`\"';")
		pgSQL := fmt.Sprintf("CREATE SCHEMA %s%s", ifNotExists, dbName)
		if _, err := ch.pgConn.Exec(ctx, pgSQL); err != nil {
			errorCode, errorMsg := ch.handler.errorMapper.MapError(err)
			return nil, mysql.NewError(errorCode, errorMsg)
		}
		ch.handler.logger.LogQuery(ch.session.ID, ch.session.User, ch.session.ClientAddr, query, time.Since(startTime).Seconds(), 0, nil)
		return &mysql.Result{Status: 0}, nil
	}

	if strings.HasPrefix(upper, "DROP DATABASE") {
		// DROP DATABASE [IF EXISTS] dbname
		idx := 2 // skip "DROP DATABASE"
		ifExists := ""
		if idx+1 < len(fields) && strings.ToUpper(fields[idx]) == "IF" && strings.ToUpper(fields[idx+1]) == "EXISTS" {
			ifExists = "IF EXISTS "
			idx += 2
		}
		if idx >= len(fields) {
			return nil, mysql.NewError(mysql.ER_SYNTAX_ERROR, "missing database name in DROP DATABASE")
		}
		dbName := strings.Trim(fields[idx], "`\"';")
		pgSQL := fmt.Sprintf("DROP SCHEMA %s%s CASCADE", ifExists, dbName)
		if _, err := ch.pgConn.Exec(ctx, pgSQL); err != nil {
			errorCode, errorMsg := ch.handler.errorMapper.MapError(err)
			return nil, mysql.NewError(errorCode, errorMsg)
		}
		ch.handler.logger.LogQuery(ch.session.ID, ch.session.User, ch.session.ClientAddr, query, time.Since(startTime).Seconds(), 0, nil)
		return &mysql.Result{Status: 0}, nil
	}

	return nil, mysql.NewError(mysql.ER_SYNTAX_ERROR, "unsupported DATABASE command")
}

// handleKillCommand maps MySQL KILL to pg_terminate_backend / pg_cancel_backend
// Uses AST parsing to extract connection ID and query-only flag.
func (ch *ConnectionHandler) handleKillCommand(ctx context.Context, query string, startTime time.Time) (*mysql.Result, error) {
	killInfo := ch.handler.stmtParser.ParseKill(query)
	if killInfo == nil {
		// AST parse failed, just return OK
		ch.handler.logger.LogQuery(ch.session.ID, ch.session.User, ch.session.ClientAddr, query, time.Since(startTime).Seconds(), 0, nil)
		return &mysql.Result{Status: 0}, nil
	}

	pgFunc := "pg_terminate_backend"
	if killInfo.QueryOnly {
		pgFunc = "pg_cancel_backend"
	}

	_, err := ch.pgConn.Exec(ctx, fmt.Sprintf("SELECT %s(%d)", pgFunc, killInfo.ConnectionID))
	if err != nil {
		ch.handler.logger.Warn("KILL command failed",
			zap.String("query", query), zap.Error(err))
	}

	ch.handler.logger.LogQuery(ch.session.ID, ch.session.User, ch.session.ClientAddr, query, time.Since(startTime).Seconds(), 0, nil)
	return &mysql.Result{Status: 0}, nil
}

// buildReturningClause renders the RETURNING clause for INSERT statements
// fetching the auto-increment key. The column name comes from the schema
// cache (pg_catalog's stored casing) and MUST be double-quoted: PostgreSQL
// folds unquoted identifiers to lowercase, so a camelCase column like
// td_conf's "Id" broke as `RETURNING Id` → `column "id" does not exist`
// (databases storing lowercase names — nacos id, azkaban nid — survived
// the bug because folding happened to match).
func buildReturningClause(autoIncrColumn string) string {
	return ` RETURNING "` + strings.ReplaceAll(autoIncrColumn, `"`, `""`) + `"`
}

// extractInsertTableName extracts the target table name from an INSERT
// statement. It handles quoted identifiers (`db`.`tbl`, "db"."tbl"),
// schema qualification, and both "tbl(cols)" and "tbl (cols)" spacing.
//
// The previous whitespace-splitting implementation returned garbage such
// as "config_info(data_id," for INSERTs whose column list follows the
// table name. Auto-increment detection then missed the table, the INSERT
// ran without RETURNING, and the OK packet's insert_id stayed 0 — silently
// breaking Connector/J getGeneratedKeys (nacos "insert config_info fail").
func extractInsertTableName(sql string) string {
	upper := strings.ToUpper(sql)
	// "INSERT IGNORE INTO" does not contain "INSERT INTO" as a substring,
	// so it needs its own probe.
	idx := strings.Index(upper, "INSERT INTO")
	kwLen := len("INSERT INTO")
	if ignoreIdx := strings.Index(upper, "INSERT IGNORE INTO"); ignoreIdx != -1 {
		idx = ignoreIdx
		kwLen = len("INSERT IGNORE INTO")
	}
	if idx == -1 {
		return ""
	}

	s := strings.TrimSpace(sql[idx+kwLen:])

	// consumeIdent reads one identifier token: `quoted`, "quoted", or a
	// bare run delimited by whitespace, '(' (start of the column list) or
	// '.' (db qualifier).
	consumeIdent := func(s string) (ident, rest string, ok bool) {
		if s == "" {
			return "", "", false
		}
		if s[0] == '`' || s[0] == '"' {
			q := s[0]
			end := strings.IndexByte(s[1:], q)
			if end < 0 {
				return "", "", false
			}
			return s[1 : 1+end], s[2+end:], true
		}
		i := 0
		for i < len(s) && s[i] != ' ' && s[i] != '\t' && s[i] != '\n' && s[i] != '(' && s[i] != '.' {
			i++
		}
		if i == 0 {
			return "", "", false
		}
		return s[:i], s[i:], true
	}

	ident, rest, ok := consumeIdent(s)
	if !ok {
		return ""
	}
	// Follow db.tbl qualification (spaces around the dot are legal).
	for {
		next := strings.TrimLeft(rest, " \t\n")
		if !strings.HasPrefix(next, ".") {
			break
		}
		part, r, partOk := consumeIdent(strings.TrimLeft(next[1:], " \t\n"))
		if !partOk {
			break
		}
		ident, rest = part, r
	}
	return ident
}

// extractCreateTableName extracts the table name from a CREATE TABLE statement
func extractCreateTableName(sql string) string {
	upper := strings.ToUpper(sql)
	idx := strings.Index(upper, "CREATE TABLE")
	if idx == -1 {
		return ""
	}

	// Skip "CREATE TABLE "
	start := idx + 12
	sql = strings.TrimSpace(sql[start:])

	// Handle "IF NOT EXISTS" clause
	if strings.HasPrefix(strings.ToUpper(sql), "IF NOT EXISTS") {
		sql = strings.TrimSpace(sql[13:])
	}

	// Remove quotes if present
	sql = strings.Trim(sql, "`\"")

	// Get the first word (table name)
	parts := strings.Fields(sql)
	if len(parts) == 0 {
		return ""
	}

	return strings.Trim(parts[0], "`\"")
}

// extractAutoIncrementColumn extracts the column name that has AUTO_INCREMENT from a CREATE TABLE statement
func extractAutoIncrementColumn(sql string) string {
	upper := strings.ToUpper(sql)

	// Check if there's an AUTO_INCREMENT keyword
	if !strings.Contains(upper, "AUTO_INCREMENT") {
		return ""
	}

	// Find the opening parenthesis for column definitions
	openParen := strings.Index(sql, "(")
	if openParen == -1 {
		return ""
	}

	// Get the column definitions part
	remaining := sql[openParen+1:]

	// Split by comma or newline to get individual column definitions
	// Handle both single-line and multi-line CREATE TABLE statements
	columnDefs := strings.FieldsFunc(remaining, func(r rune) bool {
		return r == ',' || r == '\n'
	})

	for _, colDef := range columnDefs {
		colDef = strings.TrimSpace(colDef)
		upperColDef := strings.ToUpper(colDef)

		if strings.Contains(upperColDef, "AUTO_INCREMENT") {
			// Extract column name from the beginning
			colDef = strings.TrimLeft(colDef, " \t`\"")

			// Get the first word (column name)
			parts := strings.Fields(colDef)
			if len(parts) > 0 {
				colName := strings.Trim(parts[0], "`\",")
				return colName
			}
		}
	}

	return ""
}

// extractAlterTableName extracts the table name from an ALTER TABLE statement
func extractAlterTableName(sql string) string {
	upper := strings.ToUpper(sql)
	idx := strings.Index(upper, "ALTER TABLE")
	if idx == -1 {
		return ""
	}

	// Skip "ALTER TABLE "
	start := idx + 11
	sql = strings.TrimSpace(sql[start:])

	// Remove quotes if present
	sql = strings.Trim(sql, "`\"")

	// Get the first word (table name)
	parts := strings.Fields(sql)
	if len(parts) == 0 {
		return ""
	}

	return strings.Trim(parts[0], "`\"")
}

// extractDropTableName extracts the table name from a DROP TABLE statement
func extractDropTableName(sql string) string {
	upper := strings.ToUpper(sql)
	idx := strings.Index(upper, "DROP TABLE")
	if idx == -1 {
		return ""
	}

	// Skip "DROP TABLE "
	start := idx + 10
	sql = strings.TrimSpace(sql[start:])

	// Handle "IF EXISTS" clause
	if strings.HasPrefix(strings.ToUpper(sql), "IF EXISTS") {
		sql = strings.TrimSpace(sql[9:])
	}

	// Remove quotes if present
	sql = strings.Trim(sql, "`\"")

	// Get the first word (table name)
	parts := strings.Fields(sql)
	if len(parts) == 0 {
		return ""
	}

	return strings.Trim(parts[0], "`\"")
}

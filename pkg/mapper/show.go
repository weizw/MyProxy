package mapper

import (
	"context"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
)

type ShowEmulator struct{}

func NewShowEmulator() *ShowEmulator {
	return &ShowEmulator{}
}

func (se *ShowEmulator) HandleShowCommand(ctx context.Context, conn *pgx.Conn, sql string) (pgx.Rows, error) {
	upperSQL := strings.ToUpper(strings.TrimSpace(sql))

	if strings.HasPrefix(upperSQL, "SHOW DATABASES") {
		return se.showDatabases(ctx, conn)
	}

	// SHOW [FULL] TABLES and SHOW TABLE STATUS are handled by the caller
	// (ConnectionHandler) before dispatch: their FROM/IN name may refer to
	// another cluster database, which the handler resolves and connects to.

	if strings.HasPrefix(upperSQL, "SHOW COLUMNS") || strings.HasPrefix(upperSQL, "SHOW FIELDS") ||
		strings.HasPrefix(upperSQL, "SHOW FULL COLUMNS") || strings.HasPrefix(upperSQL, "SHOW FULL FIELDS") {
		return se.showColumns(ctx, conn, sql)
	}

	if strings.HasPrefix(upperSQL, "DESCRIBE ") || strings.HasPrefix(upperSQL, "DESC ") {
		return se.describe(ctx, conn, sql)
	}

	if strings.HasPrefix(upperSQL, "SHOW CREATE TABLE") {
		return se.showCreateTable(ctx, conn, sql)
	}

	if strings.HasPrefix(upperSQL, "SHOW INDEX") {
		return se.showIndex(ctx, conn, sql)
	}

	// Connector/J 5.1 runs SHOW COLLATION during connect (buildCollationMapping)
	// and SHOW CHARACTER SET on charset negotiation; both must answer with
	// MySQL's column shapes (see show_collation.go).
	if strings.HasPrefix(upperSQL, "SHOW COLLATION") {
		return se.showCollation(ctx, conn, sql)
	}

	if strings.HasPrefix(upperSQL, "SHOW CHARACTER SET") || strings.HasPrefix(upperSQL, "SHOW CHARSET") {
		return se.showCharset(ctx, conn, sql)
	}

	if strings.HasPrefix(upperSQL, "SHOW STATUS") {
		return se.showStatus(ctx, conn)
	}

	if strings.HasPrefix(upperSQL, "SHOW VARIABLES") ||
		strings.HasPrefix(upperSQL, "SHOW SESSION VARIABLES") ||
		strings.HasPrefix(upperSQL, "SHOW LOCAL VARIABLES") {
		return se.showVariables(ctx, conn, sql)
	}

	if strings.HasPrefix(upperSQL, "SHOW SESSION STATUS") ||
		strings.HasPrefix(upperSQL, "SHOW LOCAL STATUS") {
		return se.showStatus(ctx, conn)
	}

	if strings.HasPrefix(upperSQL, "SHOW GLOBAL VARIABLES") {
		return se.showGlobalVariables(ctx, conn, sql)
	}

	if strings.HasPrefix(upperSQL, "SHOW GLOBAL STATUS") {
		return se.showGlobalStatus(ctx, conn, sql)
	}

	if strings.HasPrefix(upperSQL, "SHOW WARNINGS") {
		return se.showWarnings(ctx, conn)
	}

	if strings.HasPrefix(upperSQL, "SHOW SLAVE STATUS") {
		return se.showSlaveStatus(ctx, conn, sql)
	}

	if strings.HasPrefix(upperSQL, "SHOW SLAVE HOSTS") || strings.HasPrefix(upperSQL, "SHOW REPLICAS") {
		return se.showSlaveHosts(ctx, conn)
	}

	if strings.HasPrefix(upperSQL, "SHOW MASTER STATUS") {
		return se.showMasterStatus(ctx, conn)
	}

	if strings.HasPrefix(upperSQL, "SHOW BINARY LOGS") || strings.HasPrefix(upperSQL, "SHOW MASTER LOGS") {
		return se.showBinaryLogs(ctx, conn)
	}

	if strings.HasPrefix(upperSQL, "SHOW PROCESSLIST") || strings.HasPrefix(upperSQL, "SHOW FULL PROCESSLIST") {
		return se.showProcessList(ctx, conn)
	}

	return nil, fmt.Errorf("unsupported SHOW command: %s", sql)
}

func (se *ShowEmulator) showDatabases(ctx context.Context, conn *pgx.Conn) (pgx.Rows, error) {
	// One proxy serves the whole cluster: a MySQL "database" is one PG
	// database (defaulting to its public schema), so list every business
	// database, hiding system databases.
	return conn.Query(ctx, ShowDatabasesSQL())
}

// showTablesPattern matches SHOW TABLES and SHOW FULL TABLES (FULL optional).
var showTablesPattern = regexp.MustCompile(`(?i)^\s*SHOW\s+(?:FULL\s+)?TABLES\b`)

var showTablesFullPattern = regexp.MustCompile(`(?i)^\s*SHOW\s+FULL\s+TABLES\b`)

// showTablesFromPattern captures the schema in [FROM|IN] <schema>, with
// optional backticks (Navicat sends FROM `<db>`).
var showTablesFromPattern = regexp.MustCompile("(?i)\\b(?:FROM|IN)\\s+`?([A-Za-z0-9_$-]+)`?")

// showTablesLikePattern captures the LIKE pattern of SHOW TABLES LIKE 'pat'.
var showTablesLikePattern = regexp.MustCompile(`(?i)\bLIKE\s+'([^']*)'`)

// showTablesTypeWherePattern captures the WHERE Table_type <op> 'literal'
// filter GUI clients use, e.g. WHERE Table_type != 'VIEW'.
var showTablesTypeWherePattern = regexp.MustCompile("(?i)\\b`?Table_type`?\\s*(!=|<>|=|NOT\\s+LIKE|LIKE)\\s*['\"]([^'\"]*)['\"]")

// sanitizeIdentHeader makes an arbitrary schema name safe to embed in a
// quoted SQL column alias (the Tables_in_<db> header).
func sanitizeIdentHeader(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_':
			b.WriteRune(r)
		default:
			b.WriteRune('_')
		}
	}
	return b.String()
}

// buildShowTablesSQL maps SHOW [FULL] TABLES [FROM|IN db] [LIKE 'pat' |
// WHERE Table_type =|!=|<>|LIKE|NOT LIKE 'lit'] to a PostgreSQL query.
//
// mysqlDB names the MySQL database for the Tables_in_<db> column header;
// pgSchema is the PostgreSQL schema to filter on. The FROM/IN name (when
// present) takes over the header, matching MySQL. The handler resolves
// FROM/IN names, which may be cluster databases, into pgSchema before
// calling. All client-supplied values are passed as bind parameters; the
// header alias is sanitized.
func buildShowTablesSQL(sql, mysqlDB, pgSchema string) (string, []interface{}, bool) {
	trimmed := strings.TrimRight(strings.TrimSpace(sql), ";")
	if !showTablesPattern.MatchString(trimmed) {
		return "", nil, false
	}
	full := showTablesFullPattern.MatchString(trimmed)

	header := "Tables"
	if m := showTablesFromPattern.FindStringSubmatch(trimmed); m != nil {
		header = "Tables_in_" + m[1]
	} else if mysqlDB != "" {
		header = "Tables_in_" + mysqlDB
	} else if pgSchema != "" {
		header = "Tables_in_" + pgSchema
	}
	headerIdent := `"` + sanitizeIdentHeader(header) + `"`

	args := []interface{}{pgSchema}
	inner := `SELECT c.relname AS ` + headerIdent + `,
  CASE c.relkind WHEN 'v' THEN 'VIEW' WHEN 'm' THEN 'VIEW' ELSE 'BASE TABLE' END AS "Table_type"
FROM pg_catalog.pg_class c
JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
WHERE c.relkind IN ('r', 'p', 'v', 'm') AND n.nspname = $1
  AND ` + systemSchemaExclusionFrag("n.nspname")

	var conds []string
	if m := showTablesTypeWherePattern.FindStringSubmatch(trimmed); m != nil {
		args = append(args, m[2])
		conds = append(conds, `t."Table_type" `+m[1]+` $`+strconv.Itoa(len(args)))
	} else if m := showTablesLikePattern.FindStringSubmatch(trimmed); m != nil {
		args = append(args, m[1])
		conds = append(conds, `t.`+headerIdent+` LIKE $`+strconv.Itoa(len(args)))
	}

	cols := `t.` + headerIdent
	if full {
		cols += `, t."Table_type"`
	}
	query := `SELECT ` + cols + ` FROM (` + inner + `) AS t`
	if len(conds) > 0 {
		query += ` WHERE ` + strings.Join(conds, ` AND `)
	}
	query += ` ORDER BY 1`
	return query, args, true
}

// IsShowTablesQuery reports whether sql is a SHOW [FULL] TABLES command.
func IsShowTablesQuery(sql string) bool {
	return showTablesPattern.MatchString(strings.TrimRight(strings.TrimSpace(sql), ";"))
}

// ExtractShowTablesFromParam returns the FROM/IN name of a SHOW [FULL]
// TABLES command, or "" if the command has no FROM/IN clause.
func ExtractShowTablesFromParam(sql string) string {
	m := showTablesFromPattern.FindStringSubmatch(strings.TrimRight(strings.TrimSpace(sql), ";"))
	if m == nil {
		return ""
	}
	return m[1]
}

// HandleShowTables executes a resolved SHOW [FULL] TABLES command.
// mysqlDB is the MySQL database name for the column header; pgSchema is
// the resolved PostgreSQL schema to filter on ("" = current schema).
func (se *ShowEmulator) HandleShowTables(ctx context.Context, conn *pgx.Conn, sql, mysqlDB, pgSchema string) (pgx.Rows, error) {
	if pgSchema == "" {
		if err := conn.QueryRow(ctx, "SELECT COALESCE(current_schema(), '')").Scan(&pgSchema); err != nil {
			return nil, fmt.Errorf("failed to resolve current schema: %w", err)
		}
	}

	query, args, handled := buildShowTablesSQL(sql, mysqlDB, pgSchema)
	if !handled {
		return nil, fmt.Errorf("unsupported SHOW command: %s", sql)
	}

	return conn.Query(ctx, query, args...)
}

// showTableStatusPattern matches SHOW TABLE STATUS (Navicat's metadata
// table listing; FULL is not valid for this command).
var showTableStatusPattern = regexp.MustCompile(`(?i)^\s*SHOW\s+TABLE\s+STATUS\b`)

// IsShowTableStatusQuery reports whether sql is a SHOW TABLE STATUS command.
func IsShowTableStatusQuery(sql string) bool {
	return showTableStatusPattern.MatchString(strings.TrimRight(strings.TrimSpace(sql), ";"))
}

// buildShowTableStatusSQL maps SHOW TABLE STATUS [FROM|IN schema] [LIKE 'pat']
// to a PostgreSQL query with MySQL's 18-column SHOW TABLE STATUS shape.
// pgSchema filters the listing; the handler resolves FROM/IN names (which
// may be cluster databases) before we get here.
func buildShowTableStatusSQL(sql, pgSchema string) (string, []interface{}, bool) {
	trimmed := strings.TrimRight(strings.TrimSpace(sql), ";")
	if !showTableStatusPattern.MatchString(trimmed) {
		return "", nil, false
	}

	if m := showTablesFromPattern.FindStringSubmatch(trimmed); m != nil {
		pgSchema = m[1]
	}

	args := []interface{}{pgSchema}
	query := `SELECT
  c.relname AS "Name",
  CASE c.relkind WHEN 'v' THEN NULL WHEN 'm' THEN NULL ELSE 'InnoDB' END AS "Engine",
  CASE c.relkind WHEN 'v' THEN NULL WHEN 'm' THEN NULL ELSE 10 END AS "Version",
  CASE c.relkind WHEN 'v' THEN NULL WHEN 'm' THEN NULL ELSE 'Dynamic' END AS "Row_format",
  CASE c.relkind WHEN 'v' THEN NULL::bigint WHEN 'm' THEN NULL::bigint ELSE c.reltuples::bigint END AS "Rows",
  CASE WHEN c.relkind IN ('v', 'm') THEN NULL::bigint WHEN c.reltuples > 0 THEN (pg_total_relation_size(c.oid) / c.reltuples)::bigint ELSE NULL::bigint END AS "Avg_row_length",
  CASE c.relkind WHEN 'v' THEN NULL::bigint WHEN 'm' THEN NULL::bigint ELSE pg_relation_size(c.oid)::bigint END AS "Data_length",
  NULL::bigint AS "Max_data_length",
  CASE WHEN c.relkind IN ('v', 'm') THEN NULL::bigint ELSE (pg_total_relation_size(c.oid) - pg_relation_size(c.oid))::bigint END AS "Index_length",
  NULL::bigint AS "Data_free",
  NULL::bigint AS "Auto_increment",
  NULL::timestamp AS "Create_time",
  NULL::timestamp AS "Update_time",
  NULL::timestamp AS "Check_time",
  CASE c.relkind WHEN 'v' THEN NULL WHEN 'm' THEN NULL ELSE 'utf8mb4_general_ci' END AS "Collation",
  NULL AS "Checksum",
  '' AS "Create_options",
  obj_description(c.oid) AS "Comment"
FROM pg_catalog.pg_class c
JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
WHERE c.relkind IN ('r', 'p', 'v', 'm')
  AND ` + systemSchemaExclusionFrag("n.nspname") + `
  AND n.nspname = $1`

	if m := showTablesLikePattern.FindStringSubmatch(trimmed); m != nil {
		args = append(args, m[1])
		query += "\n  AND c.relname LIKE $2"
	}
	query += "\nORDER BY c.relname"

	return query, args, true
}

// HandleShowTableStatus executes a resolved SHOW TABLE STATUS command.
func (se *ShowEmulator) HandleShowTableStatus(ctx context.Context, conn *pgx.Conn, sql string) (pgx.Rows, error) {
	var pgSchema string
	if err := conn.QueryRow(ctx, "SELECT COALESCE(current_schema(), '')").Scan(&pgSchema); err != nil {
		return nil, fmt.Errorf("failed to resolve current schema: %w", err)
	}

	query, args, handled := buildShowTableStatusSQL(sql, pgSchema)
	if !handled {
		return nil, fmt.Errorf("unsupported SHOW command: %s", sql)
	}

	return conn.Query(ctx, query, args...)
}

func (se *ShowEmulator) showColumns(ctx context.Context, conn *pgx.Conn, sql string) (pgx.Rows, error) {
	tableName := se.extractTableName(sql)
	if tableName == "" {
		return nil, fmt.Errorf("table name not found in: %s", sql)
	}

	// Clean backticks from the full table name (handles `schema`.`table` format)
	tableName = strings.ReplaceAll(tableName, "`", "")

	// Handle schema.table format (e.g., public.users)
	schemaName := "current_schema()"
	if strings.Contains(tableName, ".") {
		parts := strings.SplitN(tableName, ".", 2)
		schemaName = fmt.Sprintf("'%s'", parts[0])
		tableName = parts[1]
	}

	// Check if this is SHOW FULL COLUMNS (needs additional fields)
	upperSQL := strings.ToUpper(sql)
	isFullColumns := strings.Contains(upperSQL, "FULL")

	var query string
	if isFullColumns {
		// SHOW FULL COLUMNS returns additional fields: Collation, Privileges, Comment
		// Map PostgreSQL types to MySQL types for compatibility with tools like go-mysql/canal
		query = fmt.Sprintf(`
			SELECT
				column_name AS "Field",
				CASE
					WHEN data_type = 'integer' THEN 'int(11)'
					WHEN data_type = 'smallint' THEN 'smallint(6)'
					WHEN data_type = 'bigint' THEN 'bigint(20)'
					WHEN data_type = 'serial' THEN 'int(11)'
					WHEN data_type = 'bigserial' THEN 'bigint(20)'
					WHEN data_type = 'character varying' THEN 'varchar(' || COALESCE(character_maximum_length::text, '255') || ')'
					WHEN data_type = 'character' THEN 'char(' || COALESCE(character_maximum_length::text, '1') || ')'
					WHEN data_type = 'text' THEN 'text'
					WHEN data_type = 'boolean' THEN 'tinyint(1)'
					WHEN data_type = 'numeric' THEN 'decimal(' || COALESCE(numeric_precision::text, '10') || ',' || COALESCE(numeric_scale::text, '0') || ')'
					WHEN data_type = 'real' THEN 'float'
					WHEN data_type = 'double precision' THEN 'double'
					WHEN data_type = 'date' THEN 'date'
					WHEN data_type = 'time without time zone' THEN 'time'
					WHEN data_type = 'time with time zone' THEN 'time'
					WHEN data_type = 'timestamp without time zone' THEN 'datetime'
					WHEN data_type = 'timestamp with time zone' THEN 'timestamp'
					WHEN data_type = 'bytea' THEN 'blob'
					WHEN data_type = 'json' THEN 'json'
					WHEN data_type = 'jsonb' THEN 'json'
					WHEN data_type = 'uuid' THEN 'char(36)'
					ELSE data_type
				END AS "Type",
				COALESCE(collation_name, '') AS "Collation",
				CASE WHEN is_nullable = 'YES' THEN 'YES' ELSE 'NO' END AS "Null",
				CASE
					WHEN EXISTS (
						SELECT 1 FROM information_schema.table_constraints tc
						JOIN information_schema.key_column_usage kcu
						ON tc.constraint_name = kcu.constraint_name
						AND tc.table_schema = kcu.table_schema
						WHERE tc.constraint_type = 'PRIMARY KEY'
						AND kcu.table_schema = %s
						AND kcu.table_name = '%s'
						AND kcu.column_name = c.column_name
					) THEN 'PRI'
					ELSE ''
				END AS "Key",
				COALESCE(column_default, '') AS "Default",
				CASE
					WHEN column_default LIKE 'nextval%%' THEN 'auto_increment'
					ELSE ''
				END AS "Extra",
				'select,insert,update,references' AS "Privileges",
				'' AS "Comment"
			FROM information_schema.columns c
			WHERE table_schema = %s
			  AND table_name = '%s'
			ORDER BY ordinal_position
		`, schemaName, tableName, schemaName, tableName)
	} else {
		query = fmt.Sprintf(`
			SELECT
				column_name AS "Field",
				CASE
					WHEN data_type = 'integer' THEN 'int(11)'
					WHEN data_type = 'smallint' THEN 'smallint(6)'
					WHEN data_type = 'bigint' THEN 'bigint(20)'
					WHEN data_type = 'character varying' THEN 'varchar(' || COALESCE(character_maximum_length::text, '255') || ')'
					WHEN data_type = 'character' THEN 'char(' || COALESCE(character_maximum_length::text, '1') || ')'
					WHEN data_type = 'text' THEN 'text'
					WHEN data_type = 'boolean' THEN 'tinyint(1)'
					WHEN data_type = 'numeric' THEN 'decimal(' || COALESCE(numeric_precision::text, '10') || ',' || COALESCE(numeric_scale::text, '0') || ')'
					WHEN data_type = 'bytea' THEN 'blob'
					ELSE data_type
				END AS "Type",
				CASE WHEN is_nullable = 'YES' THEN 'YES' ELSE 'NO' END AS "Null",
				COALESCE(column_default, '') AS "Default",
				'' AS "Key",
				'' AS "Extra"
			FROM information_schema.columns
			WHERE table_schema = %s
			  AND table_name = '%s'
			ORDER BY ordinal_position
		`, schemaName, tableName)
	}

	return conn.Query(ctx, query)
}

func (se *ShowEmulator) describe(ctx context.Context, conn *pgx.Conn, sql string) (pgx.Rows, error) {
	parts := strings.Fields(sql)
	if len(parts) < 2 {
		return nil, fmt.Errorf("invalid DESCRIBE command: %s", sql)
	}

	tableName := strings.Trim(parts[1], "`\"';")

	query := fmt.Sprintf(`
		SELECT
			column_name AS "Field",
			CASE WHEN data_type = 'bytea' THEN 'blob' ELSE data_type END AS "Type",
			is_nullable AS "Null",
			column_default AS "Default",
			CASE
				WHEN EXISTS (
					SELECT 1 FROM information_schema.key_column_usage kcu
					WHERE kcu.table_schema = current_schema()
					  AND kcu.table_name = c.table_name
					  AND kcu.column_name = c.column_name
				) THEN 'PRI'
				ELSE ''
			END AS "Key",
			CASE
				WHEN column_default LIKE 'nextval%%' THEN 'auto_increment'
				ELSE ''
			END AS "Extra"
		FROM information_schema.columns c
		WHERE c.table_schema = current_schema()
		  AND c.table_name = '%s'
		ORDER BY c.ordinal_position
	`, tableName)

	return conn.Query(ctx, query)
}

func (se *ShowEmulator) showCreateTable(ctx context.Context, conn *pgx.Conn, sql string) (pgx.Rows, error) {
	parts := strings.Fields(sql)
	if len(parts) < 4 {
		return nil, fmt.Errorf("invalid SHOW CREATE TABLE command: %s", sql)
	}

	tableName := strings.Trim(parts[3], "`\"';")

	query := fmt.Sprintf(`
		SELECT
			'%s' AS "Table",
			'CREATE TABLE %s (...) ' AS "Create Table"
	`, tableName, tableName)

	return conn.Query(ctx, query)
}

func (se *ShowEmulator) showIndex(ctx context.Context, conn *pgx.Conn, sql string) (pgx.Rows, error) {
	tableName := se.extractTableName(sql)
	if tableName == "" {
		return nil, fmt.Errorf("table name not found in: %s", sql)
	}

	// Clean backticks from the full table name (handles `schema`.`table` format)
	tableName = strings.ReplaceAll(tableName, "`", "")

	// Handle schema.table format
	schemaName := "current_schema()"
	if strings.Contains(tableName, ".") {
		parts := strings.SplitN(tableName, ".", 2)
		schemaName = fmt.Sprintf("'%s'", parts[0])
		tableName = parts[1]
	}

	// Return MySQL-compatible SHOW INDEX output with proper column information
	// This includes PRIMARY KEY and other indexes
	// Map PostgreSQL primary key index (_pkey suffix) to MySQL's PRIMARY
	query := fmt.Sprintf(`
		SELECT
			'%s' AS "Table",
			CASE WHEN i.indisunique THEN 0 ELSE 1 END AS "Non_unique",
			CASE WHEN i.indisprimary THEN 'PRIMARY' ELSE ic.relname END AS "Key_name",
			a.attnum AS "Seq_in_index",
			a.attname AS "Column_name",
			'A' AS "Collation",
			0::bigint AS "Cardinality",
			NULL AS "Sub_part",
			NULL AS "Packed",
			CASE WHEN a.attnotnull THEN '' ELSE 'YES' END AS "Null",
			'BTREE' AS "Index_type",
			'' AS "Comment",
			'' AS "Index_comment",
			'YES' AS "Visible"
		FROM pg_index i
		JOIN pg_class t ON t.oid = i.indrelid
		JOIN pg_class ic ON ic.oid = i.indexrelid
		JOIN pg_namespace n ON n.oid = t.relnamespace
		JOIN pg_attribute a ON a.attrelid = t.oid AND a.attnum = ANY(i.indkey)
		WHERE n.nspname = %s
		  AND t.relname = '%s'
		ORDER BY
			CASE WHEN i.indisprimary THEN 0 ELSE 1 END,
			ic.relname, a.attnum
	`, tableName, schemaName, tableName)

	return conn.Query(ctx, query)
}

func (se *ShowEmulator) showCollation(ctx context.Context, conn *pgx.Conn, sql string) (pgx.Rows, error) {
	likePattern := ""
	if m := showTablesLikePattern.FindStringSubmatch(sql); m != nil {
		likePattern = m[1]
	}
	query, args := BuildShowCollationSQL(likePattern)
	return conn.Query(ctx, query, args...)
}

func (se *ShowEmulator) showCharset(ctx context.Context, conn *pgx.Conn, sql string) (pgx.Rows, error) {
	likePattern := ""
	if m := showTablesLikePattern.FindStringSubmatch(sql); m != nil {
		likePattern = m[1]
	}
	query, args := BuildShowCharsetSQL(likePattern)
	return conn.Query(ctx, query, args...)
}

func (se *ShowEmulator) showStatus(ctx context.Context, conn *pgx.Conn) (pgx.Rows, error) {
	query := `
		SELECT 'Uptime' AS "Variable_name", '0' AS "Value"
		UNION ALL
		SELECT 'Threads_connected', '1'
		UNION ALL
		SELECT 'Questions', '0'
		UNION ALL
		SELECT 'Slow_queries', '0'
	`
	return conn.Query(ctx, query)
}

func (se *ShowEmulator) showVariables(ctx context.Context, conn *pgx.Conn, sql string) (pgx.Rows, error) {
	upperSQL := strings.ToUpper(sql)

	if strings.Contains(upperSQL, "LIKE") {
		parts := strings.Split(sql, "LIKE")
		if len(parts) > 1 {
			pattern := strings.TrimSpace(parts[1])
			pattern = strings.Trim(pattern, "'\"")

			version := "5.7.42"
			if v, found, err := GetMySQLVarValue(ctx, conn, "version"); err == nil && found && v != "" {
				version = v
			}

			// Answer from the proxy's own variable registry (MySQL's
			// universe), never pg_settings: MySql.Data 8.x probes
			// `SHOW VARIABLES LIKE 'character_set_%'` during connect and
			// crashes parsing an empty result before any query is sent.
			query, args := BuildShowVariablesLikeSQL(pattern, version)
			return conn.Query(ctx, query, args...)
		}
	}

	// The version row must carry the configured MySQL version: Connector/J
	// parses it as a MySQL version string, and PostgreSQL's version() would
	// crash the 5.1 driver during connect.
	version := "5.7.42"
	if v, found, err := GetMySQLVarValue(ctx, conn, "version"); err == nil && found && v != "" {
		version = v
	}

	query, args := BuildShowVariablesSQL(version)
	return conn.Query(ctx, query, args...)
}

// likeMatch reports whether name matches a MySQL LIKE pattern
// (case-insensitive; % matches any run, _ matches one char).
func likeMatch(pattern, name string) bool {
	// DP table: (i bytes of pattern) x (j bytes of name) — byte-wise is
	// safe here: names and patterns are ASCII.
	p := []byte(pattern)
	s := []byte(name)
	m := len(p)
	n := len(s)
	dp := make([]bool, (m+1)*(n+1))
	at := func(i, j int) bool { return dp[i*(n+1)+j] }
	set := func(i, j int, v bool) { dp[i*(n+1)+j] = v }

	set(0, 0, true)
	for j := 1; j <= n; j++ {
		set(0, j, false)
	}
	for i := 1; i <= m; i++ {
		pc := lowerByte(p[i-1])
		set(i, 0, at(i-1, 0) && pc == '%')
		for j := 1; j <= n; j++ {
			sc := lowerByte(s[j-1])
			switch pc {
			case '%':
				set(i, j, at(i-1, j) || at(i, j-1))
			case '_':
				set(i, j, at(i-1, j-1))
			default:
				set(i, j, at(i-1, j-1) && pc == sc)
			}
		}
	}
	return at(m, n)
}

func lowerByte(b byte) byte {
	if b >= 'A' && b <= 'Z' {
		return b + 32
	}
	return b
}

// BuildShowVariablesLikeSQL returns the SHOW VARIABLES LIKE 'pat' result:
// the rows of the proxy's variable registry (the same universe
// BuildShowVariablesSQL serves) filtered by a MySQL LIKE pattern
// (case-insensitive). Never falls back to pg_settings — MySQL variables do
// not exist there, and drivers such as MySql.Data 8.x crash on the empty
// result during connect. A pattern matching nothing yields a well-formed
// typed empty set (''::text columns), never NULL-typed columns.
func BuildShowVariablesLikeSQL(pattern, versionValue string) (string, []interface{}) {
	rows := showVariablesRegistry(versionValue)

	var matched [][2]string
	for _, r := range rows {
		if likeMatch(pattern, r[0]) {
			matched = append(matched, [2]string{r[0], r[1]})
		}
	}

	if len(matched) == 0 {
		// Typed empty set: text columns (not NULL), zero rows.
		return `SELECT ''::text AS "Variable_name", ''::text AS "Value" WHERE false`, nil
	}

	var b strings.Builder
	b.WriteString(`SELECT '` + matched[0][0] + `' AS "Variable_name", ` + matched[0][1] + ` AS "Value"`)
	for _, r := range matched[1:] {
		b.WriteString("\nUNION ALL\nSELECT '" + r[0] + "', " + r[1])
	}
	return b.String(), nil
}

// showVariablesRegistry returns the (name, SQL-literal value) rows of the
// variable registry, with the version row bound to the configured value.
func showVariablesRegistry(versionValue string) [][2]string {
	rows := [][2]string{
		{"version", "'" + versionValue + "'"},
		{"version_comment", "'MySQL Community Server (GPL)'"},
		{"version_compile_machine", "'x86_64'"},
		{"version_compile_os", "'Linux'"},
		{"protocol_version", "'10'"},
		{"autocommit", "'ON'"},
		{"auto_increment_increment", "'1'"},
		{"auto_increment_offset", "'1'"},
		{"character_set_client", "'utf8mb4'"},
		{"character_set_connection", "'utf8mb4'"},
		{"character_set_results", "'utf8mb4'"},
		{"character_set_server", "'utf8mb4'"},
		{"character_set_database", "'utf8mb4'"},
		{"character_set_system", "'utf8'"},
		{"collation_connection", "'utf8mb4_general_ci'"},
		{"collation_database", "'utf8mb4_general_ci'"},
		{"collation_server", "'utf8mb4_general_ci'"},
		{"init_connect", "''"},
		{"interactive_timeout", "'28800'"},
		{"wait_timeout", "'28800'"},
		{"net_read_timeout", "'30'"},
		{"net_write_timeout", "'60'"},
		{"license", "'GPL'"},
		{"lower_case_file_system", "'OFF'"},
		{"lower_case_table_names", "'1'"},
		{"max_allowed_packet", "'67108864'"},
		{"max_connections", "'151'"},
		{"net_buffer_length", "'16384'"},
		{"max_join_size", "'18446744073709551615'"},
		{"have_query_cache", "'YES'"},
		{"query_cache_size", "'1048576'"},
		{"query_cache_type", "'OFF'"},
		{"sql_auto_is_null", "'OFF'"},
		{"sql_mode", "'TRADITIONAL'"},
		{"system_time_zone", "'UTC'"},
		{"time_zone", "'SYSTEM'"},
		{"transaction_isolation", "'READ-COMMITTED'"},
		{"tx_isolation", "'READ-COMMITTED'"},
		{"have_ssl", "'DISABLED'"},
		{"have_openssl", "'DISABLED'"},
		{"default_storage_engine", "'InnoDB'"},
		{"storage_engine", "'InnoDB'"},
		{"performance_schema", "'OFF'"},
		{"read_only", "'OFF'"},
	}
	return rows
}

// BuildShowVariablesSQL returns the SHOW VARIABLES result: a MySQL-shaped
// (Variable_name, Value) table with the variable set MySQL clients consume
// after connecting. Connector/J loads all rows into a map and then reads
// many keys by name (sql_mode, tx_isolation, max_allowed_packet,
// sql_auto_is_null, have_ssl, ...), so the set must be comprehensive and
// consistent with @@variable answers. The row set lives in
// showVariablesRegistry (single source, shared with the LIKE path).
func BuildShowVariablesSQL(versionValue string) (string, []interface{}) {
	rows := showVariablesRegistry(versionValue)

	var b strings.Builder
	b.WriteString(`SELECT 'version' AS "Variable_name", $1 AS "Value"`)
	for _, r := range rows {
		if r[0] == "version" {
			continue // already emitted above with the bound value
		}
		b.WriteString("\nUNION ALL\nSELECT '" + r[0] + "', " + r[1])
	}

	return b.String(), []interface{}{versionValue}
}

func (se *ShowEmulator) showWarnings(ctx context.Context, conn *pgx.Conn) (pgx.Rows, error) {
	query := `
		SELECT
			'Warning' AS "Level",
			0 AS "Code",
			'' AS "Message"
		LIMIT 0
	`
	return conn.Query(ctx, query)
}

func (se *ShowEmulator) extractTableName(sql string) string {
	upperSQL := strings.ToUpper(sql)

	keywords := []string{"FROM", "IN", "COLUMNS", "FIELDS", "INDEX"}
	for _, keyword := range keywords {
		if idx := strings.Index(upperSQL, keyword); idx != -1 {
			remaining := sql[idx+len(keyword):]
			parts := strings.Fields(remaining)
			if len(parts) > 0 {
				tableName := strings.Trim(parts[0], "`\"';")
				return tableName
			}
		}
	}

	parts := strings.Fields(sql)
	if len(parts) >= 2 {
		return strings.Trim(parts[len(parts)-1], "`\"';")
	}

	return ""
}

// HandleSetCommand is a simple string-based fallback for SET commands
// when AST parsing fails. The primary SET handling is done via AST in the handler.
func (se *ShowEmulator) HandleSetCommand(ctx context.Context, sql string, sessionVars map[string]interface{}) error {
	normalizedSQL := strings.TrimSpace(sql)
	upperSQL := strings.ToUpper(normalizedSQL)

	if !strings.HasPrefix(upperSQL, "SET ") {
		return fmt.Errorf("not a SET command: %s", sql)
	}

	assignment := strings.TrimSpace(normalizedSQL[len("SET "):])

	// Handle SET NAMES charset [COLLATE collation]
	fields := strings.Fields(assignment)
	if len(fields) >= 2 && strings.EqualFold(fields[0], "NAMES") {
		charset := strings.Trim(fields[1], "'\"")
		sessionVars["names"] = charset
		sessionVars["character_set_client"] = charset
		sessionVars["character_set_connection"] = charset
		sessionVars["character_set_results"] = charset

		if len(fields) >= 4 && strings.EqualFold(fields[2], "COLLATE") {
			sessionVars["collation_connection"] = strings.Trim(fields[3], "'\"")
		}

		return nil
	}

	// Strip scope prefixes
	upperAssign := strings.ToUpper(assignment)
	for _, prefix := range []string{"GLOBAL ", "SESSION ", "@@GLOBAL.", "@@SESSION.", "@@"} {
		if strings.HasPrefix(upperAssign, prefix) {
			assignment = assignment[len(prefix):]
			break
		}
	}

	parts := strings.SplitN(assignment, "=", 2)
	if len(parts) != 2 {
		return fmt.Errorf("invalid SET syntax: %s", sql)
	}

	varName := strings.TrimSpace(parts[0])
	varValue := strings.TrimSpace(parts[1])
	varValue = strings.Trim(varValue, "'\"")

	sessionVars[varName] = varValue
	return nil
}

func (se *ShowEmulator) HandleUseCommand(ctx context.Context, conn *pgx.Conn, sql string) error {
	parts := strings.Fields(sql)
	if len(parts) < 2 {
		return fmt.Errorf("invalid USE command: %s", sql)
	}

	dbName := strings.Trim(parts[1], "`\"';")

	_, err := conn.Exec(ctx, BuildUseSearchPathSQL(dbName))
	return err
}

// showGlobalVariables handles SHOW GLOBAL VARIABLES queries
// This is needed for MySQL replication clients like go-mysql/canal
func (se *ShowEmulator) showGlobalVariables(ctx context.Context, conn *pgx.Conn, sql string) (pgx.Rows, error) {
	upperSQL := strings.ToUpper(sql)

	// Handle LIKE patterns for specific variables
	if strings.Contains(upperSQL, "LIKE") {
		parts := strings.Split(upperSQL, "LIKE")
		if len(parts) > 1 {
			pattern := strings.TrimSpace(parts[1])
			pattern = strings.Trim(pattern, "'\"")
			pattern = strings.ToLower(pattern)
			pattern = strings.ReplaceAll(pattern, "%", "")

			// Look up in variable mapping table first
			if value, found, err := GetMySQLVarValue(ctx, conn, pattern); found {
				if err != nil {
					return nil, err
				}
				query := fmt.Sprintf(`SELECT '%s' AS "Variable_name", '%s' AS "Value"`, pattern, value)
				return conn.Query(ctx, query)
			}

			// Fallback: hardcoded binlog replication variables
			switch pattern {
			case "binlog_format":
				return conn.Query(ctx, `SELECT 'binlog_format' AS "Variable_name", 'ROW' AS "Value"`)
			case "binlog_row_image":
				return conn.Query(ctx, `SELECT 'binlog_row_image' AS "Variable_name", 'FULL' AS "Value"`)
			case "server_id":
				return conn.Query(ctx, `SELECT 'server_id' AS "Variable_name", '1' AS "Value"`)
			case "server_uuid":
				return conn.Query(ctx, `SELECT 'server_uuid' AS "Variable_name", '38db14f0-9bcc-487a-8001-9bcc38db18d8' AS "Value"`)
			case "gtid_mode":
				return conn.Query(ctx, `SELECT 'gtid_mode' AS "Variable_name", 'OFF' AS "Value"`)
			case "log_bin":
				return conn.Query(ctx, `SELECT 'log_bin' AS "Variable_name", 'ON' AS "Value"`)
			case "binlog_checksum":
				return conn.Query(ctx, `SELECT 'binlog_checksum' AS "Variable_name", 'CRC32' AS "Value"`)
			}
		}
	}

	// Default: return common MySQL global variables
	query := `
		SELECT 'binlog_format' AS "Variable_name", 'ROW' AS "Value"
		UNION ALL SELECT 'binlog_row_image', 'FULL'
		UNION ALL SELECT 'server_id', '1'
		UNION ALL SELECT 'log_bin', 'ON'
		UNION ALL SELECT 'gtid_mode', 'OFF'
		UNION ALL SELECT 'binlog_checksum', 'CRC32'
		UNION ALL SELECT 'max_allowed_packet', '67108864'
		UNION ALL SELECT 'character_set_server', 'utf8mb4'
		UNION ALL SELECT 'collation_server', 'utf8mb4_general_ci'
	`
	return conn.Query(ctx, query)
}

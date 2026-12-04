package mapper

import (
	"context"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
)

// MySQL information_schema emulation.
//
// GUI clients (Navicat, MySQL Workbench, DBeaver) query MySQL-specific
// metadata tables right after connecting, e.g.
//
//	SELECT * FROM information_schema.ENGINES
//
// PostgreSQL's information_schema only contains the ANSI subset, so these
// queries surface as PG 42P01 and reach the client as MySQL error 1146
// ("relation does not exist"). This layer emulates the MySQL tables:
//
//   - MySQL-only static tables (ENGINES): synthetic rows.
//   - Tables mappable onto the PG catalog (SCHEMATA, TABLES, COLUMNS,
//     STATISTICS, KEY_COLUMN_USAGE): remapped from pg_catalog with
//     MySQL-style column aliases.
//   - Everything else: empty result set, so clients degrade gracefully
//     instead of erroring.

// Matches "FROM information_schema." / "JOIN `information_schema`." etc.,
// but not string literals like WHERE note = 'information_schema.ENGINES'.
var infoSchemaRefPattern = regexp.MustCompile(`(?i)(?:\bfrom\b|\bjoin\b)\s+` + "`?" + `information_schema` + "`?" + `\s*\.\s*`)

// Captures the table name in the first FROM/JOIN information_schema.<table>.
var infoSchemaTablePattern = regexp.MustCompile(`(?i)(?:\bfrom\b|\bjoin\b)\s+` + "`?" + `information_schema` + "`?" + `\s*\.\s*` + "`?" + `([a-zA-Z0-9_$]+)` + "`?")

var infoSchemaLimitPattern = regexp.MustCompile(`(?i)\blimit\s+(\d+)\s*(?:;|$)`)

var infoSchemaWherePattern = regexp.MustCompile(`(?i)\bwhere\b`)

var infoSchemaOrPattern = regexp.MustCompile(`(?i)\bor\b`)

var infoSchemaAndPattern = regexp.MustCompile(`(?i)\band\b`)

// systemSchemaExclusionFrag returns a SQL predicate that hides PostgreSQL /
// openGauss / Vastbase internal schemas from MySQL clients. Covers:
//   - PG core catalogs (pg_catalog, information_schema, pg_toast, pg_temp*)
//   - openGauss internals (cstore, snapshot, blockchain, sqladvisor, db4ai,
//     dbe_*, pkg_*)
//   - the MySQL-compat "def" catalog (hosts gs_auditing_policy etc.)
//   - Vastbase Oracle-compat schemas (audit, dbms_*, sys, wmsys, xmltype)
//
// Verified against a live Vastbase pg_namespace listing: only "public"
// remains visible afterwards.
func systemSchemaExclusionFrag(col string) string {
	return fmt.Sprintf(`%s NOT IN ('pg_catalog', 'information_schema', 'pg_toast', 'cstore', 'snapshot', 'blockchain', 'sqladvisor', 'db4ai', 'def', 'sys', 'wmsys', 'xmltype', 'audit')
  AND substr(%s, 1, 8) <> 'pg_temp_'
  AND substr(%s, 1, 13) <> 'pg_toast_temp'
  AND substr(%s, 1, 4) <> 'dbe_'
  AND substr(%s, 1, 4) <> 'pkg_'
  AND substr(%s, 1, 5) <> 'dbms_'`, col, col, col, col, col, col)
}

// IsHiddenSystemSchema reports whether name is an internal schema that must
// never be shown to MySQL clients nor accepted by USE. Besides PostgreSQL /
// openGauss internal schemas this covers "def": Vastbase's MySQL-compat
// layer uses it to host internal system tables (gs_auditing_policy, ...)
// and reports it as the default database, which GUI clients then adopt.
// Vastbase Oracle-compat schemas (audit, dbms_*, sys, wmsys, xmltype) are
// hidden as well.
func IsHiddenSystemSchema(name string) bool {
	lower := strings.ToLower(name)
	switch lower {
	case "def", "pg_catalog", "information_schema", "pg_toast",
		"cstore", "snapshot", "blockchain", "sqladvisor", "db4ai",
		"sys", "wmsys", "xmltype", "audit":
		return true
	}
	for _, prefix := range []string{"pg_temp_", "pg_toast_temp", "dbe_", "pkg_", "dbms_"} {
		if strings.HasPrefix(lower, prefix) {
			return true
		}
	}
	return false
}

// IsInformationSchemaQuery reports whether the query references an
// information_schema table (case-insensitive, backtick-tolerant).
func IsInformationSchemaQuery(query string) bool {
	return infoSchemaRefPattern.MatchString(query)
}

// filterCond is one pushable filter extracted from the client's WHERE clause.
type filterCond struct {
	column         string // "table_schema" | "table_name"
	op             string // "=" | "like"
	value          string // quoted value, meaningful when !isCurrentSchema
	isCurrentSchema bool  // TABLE_x = DATABASE() / SCHEMA() / CURRENT_SCHEMA()
	ok             bool
}

// infoFilters holds at most one schema and one table filter.
type infoFilters struct {
	schema filterCond
	table  filterCond
}

func parseInfoFilters(query string) *infoFilters {
	loc := infoSchemaWherePattern.FindStringIndex(query)
	if loc == nil {
		return nil
	}
	wherePart := query[loc[1]:]

	// OR between conditions makes pushdown unsafe: return no filters
	// (the full table is returned and the client filters client-side).
	if infoSchemaOrPattern.MatchString(wherePart) {
		return nil
	}

	var f infoFilters
	for _, raw := range infoSchemaAndPattern.Split(wherePart, -1) {
		cond := parseFilterCond(raw)
		if !cond.ok {
			continue
		}
		if cond.column == "table_schema" && !f.schema.ok {
			f.schema = cond
		}
		if cond.column == "table_name" && !f.table.ok {
			f.table = cond
		}
	}
	return &f
}

// parseFilterCond recognizes `<column> = 'v' | "v" | `v`` and
// `<column> = DATABASE()|SCHEMA()|CURRENT_SCHEMA()` and `<column> LIKE 'v'`.
func parseFilterCond(cond string) filterCond {
	cond = strings.TrimSpace(cond)
	for _, column := range []string{"table_schema", "table_name"} {
		if len(cond) <= len(column) || !strings.EqualFold(cond[:len(column)], column) {
			continue
		}
		rest := strings.TrimSpace(cond[len(column):])

		var op string
		switch {
		case strings.HasPrefix(rest, "="):
			op, rest = "=", strings.TrimSpace(rest[1:])
		case len(rest) >= 4 && strings.EqualFold(rest[:4], "like"):
			op, rest = "like", strings.TrimSpace(rest[4:])
		default:
			continue // not a filter on this column (e.g. IS NOT NULL)
		}

		if len(rest) >= 2 && (rest[0] == '\'' || rest[0] == '"' || rest[0] == '`') {
			quote := rest[0]
			if end := strings.IndexByte(rest[1:], quote); end >= 0 {
				return filterCond{column: column, op: op, value: rest[1 : 1+end], ok: true}
			}
			continue
		}

		switch strings.ToLower(rest) {
		case "database()", "schema()", "current_schema()":
			return filterCond{column: column, op: "=", isCurrentSchema: true, ok: true}
		}
	}
	return filterCond{}
}

// pushWhere renders the filters as PG SQL fragments bound to pgx placeholders.
func (f *infoFilters) pushWhere(schemaCol, tableCol string, args *[]interface{}) []string {
	if f == nil {
		return nil
	}
	var conds []string
	for _, c := range []struct {
		cond    filterCond
		colExpr string
	}{
		{f.schema, schemaCol},
		{f.table, tableCol},
	} {
		if !c.cond.ok {
			continue
		}
		if c.cond.isCurrentSchema {
			conds = append(conds, c.colExpr+" = current_schema()")
			continue
		}
		*args = append(*args, c.cond.value)
		placeholder := "$" + strconv.Itoa(len(*args))
		if c.cond.op == "like" {
			conds = append(conds, c.colExpr+" LIKE "+placeholder)
		} else {
			conds = append(conds, c.colExpr+" = "+placeholder)
		}
	}
	return conds
}

// InfoSchemaTableName returns the uppercase name of the first
// information_schema table referenced by the query, or "" if none.
func InfoSchemaTableName(query string) string {
	return extractInfoSchemaTable(query)
}

func extractInfoSchemaTable(query string) string {
	m := infoSchemaTablePattern.FindStringSubmatch(query)
	if m == nil {
		return ""
	}
	return strings.ToUpper(m[1])
}

func extractLimit(query string) string {
	m := infoSchemaLimitPattern.FindStringSubmatch(query)
	if m == nil {
		return ""
	}
	return "LIMIT " + m[1]
}

// buildInfoSchemaSQL is the pure core of the emulation: it maps a client
// information_schema query to a PostgreSQL query (with args) or reports
// handled=false when the query is not an information_schema query.
func buildInfoSchemaSQL(query string) (string, []interface{}, bool) {
	if !IsInformationSchemaQuery(query) {
		return "", nil, false
	}

	lowerQuery := strings.ToLower(query)

	// Multi-table JOINs and repeated metadata references are too complex to
	// rewrite safely: degrade to an empty result (clients handle it).
	if strings.Count(lowerQuery, "information_schema") >= 2 || strings.Contains(lowerQuery, " join ") {
		return emptyInfoSchemaSQL(), nil, true
	}

	tableName := extractInfoSchemaTable(query)
	if tableName == "" {
		return emptyInfoSchemaSQL(), nil, true
	}

	filters := parseInfoFilters(query)
	limit := extractLimit(query)

	var (
		pgSQL string
		args  []interface{}
	)
	switch tableName {
	case "ENGINES":
		pgSQL = enginesSQL(limit)
	case "SCHEMATA":
		pgSQL, args = schemataSQL(filters, limit)
	case "TABLES":
		pgSQL, args = tablesSQL(filters, limit)
	case "COLUMNS":
		pgSQL, args = columnsSQL(filters, limit)
	case "STATISTICS":
		pgSQL, args = statisticsSQL(filters, limit)
	case "KEY_COLUMN_USAGE":
		pgSQL, args = keyColumnUsageSQL(filters, limit)
	default:
		return emptyInfoSchemaSQL(), nil, true
	}
	return pgSQL, args, true
}

func emptyInfoSchemaSQL() string {
	// Unknown metadata tables must yield an empty (never erroring) result.
	return `SELECT NULL::text AS "TABLE_NAME" WHERE false`
}

// HandleInformationSchemaQuery emulates MySQL information_schema queries.
// The second return value reports whether the query was handled; when
// false, the caller must continue with its normal processing path.
func (se *ShowEmulator) HandleInformationSchemaQuery(ctx context.Context, conn *pgx.Conn, sql string) (pgx.Rows, bool, error) {
	pgSQL, args, handled := buildInfoSchemaSQL(sql)
	if !handled {
		return nil, false, nil
	}
	rows, err := conn.Query(ctx, pgSQL, args...)
	if err != nil {
		return nil, true, err
	}
	return rows, true, nil
}

// ---------- per-table emulations ----------

func enginesSQL(limit string) string {
	q := `SELECT 'InnoDB' AS "Engine", 'DEFAULT' AS "Support", 'InnoDB storage engine, emulated on PostgreSQL' AS "Comment", 'YES' AS "Transactions", 'YES' AS "XA", 'YES' AS "Savepoints"
UNION ALL SELECT 'MEMORY', 'YES', 'Hash based, stored in memory, useful for temporary tables', 'NO', 'NO', 'NO'
UNION ALL SELECT 'MyISAM', 'YES', 'MyISAM storage engine, emulated on PostgreSQL', 'NO', 'NO', 'NO'
UNION ALL SELECT 'CSV', 'YES', 'CSV storage engine, emulated on PostgreSQL', 'NO', 'NO', 'NO'
UNION ALL SELECT 'ARCHIVE', 'YES', 'Archive storage engine, emulated on PostgreSQL', 'NO', 'NO', 'NO'
UNION ALL SELECT 'BLACKHOLE', 'YES', '/dev/null storage engine (anything written to it disappears)', 'NO', 'NO', 'NO'`
	if limit != "" {
		q += "\n" + limit
	}
	return q
}

func schemataSQL(filters *infoFilters, limit string) (string, []interface{}) {
	// SCHEMATA lists the cluster's databases, mirroring SHOW DATABASES (a
	// MySQL "database" is one PG database in this mapping). pg_database is
	// cluster-wide, visible from any connection.
	var args []interface{}
	q := `SELECT
  'def' AS "CATALOG_NAME",
  d.datname AS "SCHEMA_NAME",
  'utf8mb4' AS "DEFAULT_CHARACTER_SET_NAME",
  'utf8mb4_general_ci' AS "DEFAULT_COLLATION_NAME",
  NULL AS "SQL_PATH"
FROM pg_catalog.pg_database d
WHERE d.datallowconn
  AND d.datname NOT IN ('template0', 'template1', 'postgres', 'vastbase')`
	if filters != nil && filters.schema.ok {
		if filters.schema.isCurrentSchema {
			q += "\n  AND d.datname = current_database()"
		} else {
			args = append(args, filters.schema.value)
			q += fmt.Sprintf("\n  AND d.datname = $%d", len(args))
		}
	}
	q += "\nORDER BY d.datname"
	if limit != "" {
		q += "\n" + limit
	}
	return q, args
}

func tablesSQL(filters *infoFilters, limit string) (string, []interface{}) {
	var args []interface{}
	q := `SELECT
  'def' AS "TABLE_CATALOG",
  n.nspname AS "TABLE_SCHEMA",
  c.relname AS "TABLE_NAME",
  CASE c.relkind WHEN 'v' THEN 'VIEW' WHEN 'm' THEN 'VIEW' ELSE 'BASE TABLE' END AS "TABLE_TYPE",
  CASE c.relkind WHEN 'v' THEN NULL WHEN 'm' THEN NULL ELSE 'InnoDB' END AS "ENGINE",
  10 AS "VERSION",
  'Dynamic' AS "ROW_FORMAT",
  CASE c.relkind WHEN 'v' THEN NULL::bigint WHEN 'm' THEN NULL::bigint ELSE c.reltuples::bigint END AS "TABLE_ROWS",
  NULL AS "AVG_ROW_LENGTH",
  CASE c.relkind WHEN 'v' THEN NULL::bigint WHEN 'm' THEN NULL::bigint ELSE pg_total_relation_size(c.oid)::bigint END AS "DATA_LENGTH",
  NULL AS "MAX_DATA_LENGTH",
  NULL AS "INDEX_LENGTH",
  NULL AS "DATA_FREE",
  NULL AS "AUTO_INCREMENT",
  NULL AS "CREATE_TIME",
  NULL AS "UPDATE_TIME",
  NULL AS "CHECK_TIME",
  CASE c.relkind WHEN 'v' THEN NULL WHEN 'm' THEN NULL ELSE 'utf8mb4_general_ci' END AS "TABLE_COLLATION",
  NULL AS "CHECKSUM",
  '' AS "CREATE_OPTIONS",
  obj_description(c.oid) AS "TABLE_COMMENT"
FROM pg_catalog.pg_class c
JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
WHERE c.relkind IN ('r', 'p', 'v', 'm')
  AND ` + systemSchemaExclusionFrag("n.nspname")
	for _, c := range filters.pushWhere("n.nspname", "c.relname", &args) {
		q += "\n  AND " + c
	}
	q += "\nORDER BY n.nspname, c.relname"
	if limit != "" {
		q += "\n" + limit
	}
	return q, args
}

func columnsSQL(filters *infoFilters, limit string) (string, []interface{}) {
	var args []interface{}
	q := `SELECT
  'def' AS "TABLE_CATALOG",
  n.nspname AS "TABLE_SCHEMA",
  c.relname AS "TABLE_NAME",
  a.attname AS "COLUMN_NAME",
  a.attnum AS "ORDINAL_POSITION",
  CASE WHEN a.atthasdef THEN pg_get_expr(ad.adbin, ad.adrelid) ELSE NULL END AS "COLUMN_DEFAULT",
  CASE WHEN a.attnotnull THEN 'NO' ELSE 'YES' END AS "IS_NULLABLE",
  CASE t.typname WHEN 'bytea' THEN 'blob' ELSE t.typname END AS "DATA_TYPE",
  NULL AS "CHARACTER_MAXIMUM_LENGTH",
  NULL AS "CHARACTER_OCTET_LENGTH",
  NULL AS "NUMERIC_PRECISION",
  NULL AS "NUMERIC_SCALE",
  NULL AS "DATETIME_PRECISION",
  CASE t.typname WHEN 'bytea' THEN 'blob' ELSE format_type(a.atttypid, a.atttypmod) END AS "COLUMN_TYPE",
  '' AS "COLUMN_KEY",
  CASE WHEN a.atthasdef AND pg_get_expr(ad.adbin, ad.adrelid) LIKE 'nextval(%' THEN 'auto_increment' ELSE '' END AS "EXTRA",
  col_description(a.attrelid, a.attnum) AS "COLUMN_COMMENT"
FROM pg_catalog.pg_attribute a
JOIN pg_catalog.pg_class c ON c.oid = a.attrelid
JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
JOIN pg_catalog.pg_type t ON t.oid = a.atttypid
LEFT JOIN pg_catalog.pg_attrdef ad ON ad.adrelid = a.attrelid AND ad.adnum = a.attnum
WHERE c.relkind IN ('r', 'p', 'v', 'm')
  AND a.attnum > 0
  AND NOT a.attisdropped
  AND ` + systemSchemaExclusionFrag("n.nspname")
	for _, c := range filters.pushWhere("n.nspname", "c.relname", &args) {
		q += "\n  AND " + c
	}
	q += "\nORDER BY n.nspname, c.relname, a.attnum"
	if limit != "" {
		q += "\n" + limit
	}
	return q, args
}

func statisticsSQL(filters *infoFilters, limit string) (string, []interface{}) {
	var args []interface{}
	q := `SELECT
  'def' AS "TABLE_CATALOG",
  n.nspname AS "TABLE_SCHEMA",
  c.relname AS "TABLE_NAME",
  CASE WHEN i.indisunique THEN 0 ELSE 1 END AS "NON_UNIQUE",
  n.nspname AS "INDEX_SCHEMA",
  ic.relname AS "INDEX_NAME",
  k.seq AS "SEQ_IN_INDEX",
  a.attname AS "COLUMN_NAME",
  'A' AS "COLLATION",
  0 AS "CARDINALITY",
  NULL AS "SUB_PART",
  NULL AS "PACKED",
  CASE WHEN a.attnotnull THEN '' ELSE 'YES' END AS "NULLABLE",
  'BTREE' AS "INDEX_TYPE",
  NULL AS "COMMENT",
  '' AS "INDEX_COMMENT"
FROM pg_catalog.pg_index i
JOIN pg_catalog.pg_class c ON c.oid = i.indrelid
JOIN pg_catalog.pg_class ic ON ic.oid = i.indexrelid
JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
CROSS JOIN LATERAL unnest(i.indkey) WITH ORDINALITY AS k(attnum, seq)
JOIN pg_catalog.pg_attribute a ON a.attrelid = c.oid AND a.attnum = k.attnum
WHERE c.relkind IN ('r', 'p')
  AND ` + systemSchemaExclusionFrag("n.nspname")
	for _, c := range filters.pushWhere("n.nspname", "c.relname", &args) {
		q += "\n  AND " + c
	}
	q += "\nORDER BY n.nspname, c.relname, ic.relname, k.seq"
	if limit != "" {
		q += "\n" + limit
	}
	return q, args
}

func keyColumnUsageSQL(filters *infoFilters, limit string) (string, []interface{}) {
	var args []interface{}
	q := `SELECT
  NULL AS "CONSTRAINT_CATALOG",
  n.nspname AS "CONSTRAINT_SCHEMA",
  con.conname AS "CONSTRAINT_NAME",
  n.nspname AS "TABLE_SCHEMA",
  c.relname AS "TABLE_NAME",
  a.attname AS "COLUMN_NAME",
  k.seq AS "ORDINAL_POSITION",
  NULL AS "POSITION_IN_UNIQUE_CONSTRAINT",
  rn.nspname AS "REFERENCED_TABLE_SCHEMA",
  rc.relname AS "REFERENCED_TABLE_NAME",
  ra.attname AS "REFERENCED_COLUMN_NAME"
FROM pg_catalog.pg_constraint con
JOIN pg_catalog.pg_class c ON c.oid = con.conrelid
JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
CROSS JOIN LATERAL unnest(con.conkey) WITH ORDINALITY AS k(attnum, seq)
JOIN pg_catalog.pg_attribute a ON a.attrelid = c.oid AND a.attnum = k.attnum
LEFT JOIN pg_catalog.pg_class rc ON rc.oid = con.confrelid
LEFT JOIN pg_catalog.pg_namespace rn ON rn.oid = rc.relnamespace
LEFT JOIN LATERAL unnest(con.confkey) WITH ORDINALITY AS rk(attnum, rseq) ON rk.rseq = k.seq
LEFT JOIN pg_catalog.pg_attribute ra ON ra.attrelid = con.confrelid AND ra.attnum = rk.attnum
WHERE con.contype IN ('p', 'f', 'u')
  AND ` + systemSchemaExclusionFrag("n.nspname")
	for _, c := range filters.pushWhere("n.nspname", "c.relname", &args) {
		q += "\n  AND " + c
	}
	q += "\nORDER BY n.nspname, c.relname, con.conname, k.seq"
	if limit != "" {
		q += "\n" + limit
	}
	return q, args
}

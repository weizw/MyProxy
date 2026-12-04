package mapper

import (
	"regexp"
	"strings"
	"sync"
)

// MySQL "database" → PostgreSQL target resolution.
//
// A single proxy instance serves an entire PG cluster: each MySQL database
// maps to one PG database defaulting to its public schema. Resolution order:
//
//	"db.schema"     → that exact (database, schema)
//	pg_database hit → (database, public)
//	schema in the current database → (current database, schema)

// IsHiddenPGDatabase reports whether name is a PostgreSQL-level database
// that must never appear in SHOW DATABASES to MySQL clients.
func IsHiddenPGDatabase(name string) bool {
	switch strings.ToLower(name) {
	case "template0", "template1", "postgres", "vastbase":
		return true
	}
	return false
}

// ShowDatabasesSQL returns the SHOW DATABASES emulation query: every
// connectable business database in the cluster, hiding system databases.
func ShowDatabasesSQL() string {
	return `
		SELECT datname AS "Database"
		FROM pg_catalog.pg_database
		WHERE datallowconn
		  AND datname NOT IN ('template0', 'template1', 'postgres', 'vastbase')
		ORDER BY datname
	`
}

// ResolveDatabaseTargetDecision is the pure core of USE resolution.
// isDatabase / isSchema report whether target exists as a pg_database /
// pg_namespace name (looked up by the caller). Hidden system schemas are
// never accepted.
func ResolveDatabaseTargetDecision(target, currentDatabase string, isDatabase, isSchema bool) (database, schema string, ok bool) {
	target = strings.TrimSpace(target)
	if target == "" {
		return "", "", false
	}
	if IsHiddenSystemSchema(target) {
		return "", "", false
	}

	// "db.schema" explicitly selects both parts.
	if i := strings.IndexByte(target, '.'); i > 0 && i < len(target)-1 {
		db := strings.TrimSpace(target[:i])
		schema := strings.TrimSpace(target[i+1:])
		if db == "" || schema == "" || IsHiddenPGDatabase(db) || IsHiddenSystemSchema(schema) {
			return "", "", false
		}
		return db, schema, true
	}

	// A database name wins (MySQL semantics: USE selects a whole database).
	if isDatabase {
		return target, "public", true
	}
	if isSchema {
		return currentDatabase, target, true
	}
	return "", "", false
}

// stripPatternCache caches compiled qualifier-strip patterns per database
// name (few entries: names come from validated USE / handshake values).
var stripPatternCache sync.Map

func stripPatternFor(db string) *regexp.Regexp {
	if v, ok := stripPatternCache.Load(db); ok {
		return v.(*regexp.Regexp)
	}
	qdb := regexp.QuoteMeta(db)
	re := regexp.MustCompile(`(?i)(\b(?:FROM|JOIN|INTO|UPDATE|TABLE|TRUNCATE|DESCRIBE|DESC)\s+|,\s+)(?:"` + qdb + `"|` + "`" + qdb + "`" + `|` + qdb + `)\s*\.`)
	v, _ := stripPatternCache.LoadOrStore(db, re)
	return v.(*regexp.Regexp)
}

// StripCurrentDatabasePrefix removes the current MySQL database qualifier
// from table references (`db`.`table` / "db"."table" / db.table) where the
// reference follows a table-position keyword (FROM, JOIN, INTO, UPDATE,
// TABLE, TRUNCATE, DESCRIBE, DESC) or a comma in a FROM list. MySQL clients
// qualify table names with their current database (e.g. Navicat's table
// viewer sends SELECT * FROM `db`.`table`); in the PostgreSQL mapping the
// tables live on the connection's schema search_path and the qualifier
// would be parsed as a nonexistent PG schema. Qualifiers naming anything
// other than the session database are left untouched.
//
// Known limitation: the pattern is keyword-anchored but not quote-aware, so
// a string literal containing the exact sequence "<keyword> `db`." would
// also be rewritten.
func StripCurrentDatabasePrefix(sql, db string) string {
	if db == "" || !strings.Contains(sql, db) {
		return sql
	}
	return stripPatternFor(db).ReplaceAllString(sql, "${1}")
}

// infoSchemaSchemaFilterPattern captures TABLE_SCHEMA = 'v' | "v" | `v` |
// DATABASE() inside a WHERE clause, for rewriting the client's MySQL
// database name into the resolved PostgreSQL schema name.
var infoSchemaSchemaFilterPattern = regexp.MustCompile("(?i)\\b`?TABLE_SCHEMA`?\\s*=\\s*(?:DATABASE\\s*\\(\\s*\\)|['\"`]([^'\"`]*)['\"`])")

// NormalizeInfoSchemaSchemaFilter rewrites the TABLE_SCHEMA filter value in
// an information_schema query to the resolved PG schema name, so the
// emulation's catalog queries filter on the right schema. Returns the
// rewritten query and whether anything changed.
func NormalizeInfoSchemaSchemaFilter(query, schema string) (string, bool) {
	if !infoSchemaSchemaFilterPattern.MatchString(query) {
		return query, false
	}
	safe := strings.ReplaceAll(schema, "'", "''")
	return infoSchemaSchemaFilterPattern.ReplaceAllLiteralString(query, "TABLE_SCHEMA='"+safe+"'"), true
}

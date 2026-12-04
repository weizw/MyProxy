package mapper

import (
	"regexp"
	"strings"
)

// selectDatabasePattern matches SELECT DATABASE() / SELECT SCHEMA() with an
// optional alias, e.g.:
//
//	SELECT DATABASE()
//	SELECT DATABASE() AS db
//	select database() AS `db`
//
// The alias group accepts backticks and double quotes.
var selectDatabasePattern = regexp.MustCompile("(?i)^\\s*SELECT\\s+(DATABASE|SCHEMA)\\s*\\(\\s*\\)\\s*(?:AS\\s+`?\"?([A-Za-z0-9_$]+)\"?`?)?\\s*;?\\s*$")

// ParseSelectDatabaseQuery reports whether the query is a bare
// SELECT DATABASE() / SELECT SCHEMA() statement. It returns the canonical
// function name (upper-cased) and the alias ("" if none).
func ParseSelectDatabaseQuery(query string) (fn, alias string, ok bool) {
	m := selectDatabasePattern.FindStringSubmatch(strings.TrimSpace(query))
	if m == nil {
		return "", "", false
	}
	return strings.ToUpper(m[1]), m[2], true
}

// QuotePGIdent returns s as a safely quoted PostgreSQL identifier.
// An unquoted identifier in SET search_path / DDL allows SQL injection
// from client input and breaks names containing spaces or quotes.
func QuotePGIdent(s string) string {
	return `"` + strings.ReplaceAll(s, `"`, `""`) + `"`
}

// BuildUseSearchPathSQL renders the SET search_path statement for USE <db>.
func BuildUseSearchPathSQL(dbName string) string {
	return "SET search_path TO " + QuotePGIdent(dbName)
}

// BuildSchemaExistsQuery returns a parameterized schema-exists probe
// used to give USE of an unknown database MySQL error 1049 instead of
// silently accepting it.
func BuildSchemaExistsQuery() string {
	return "SELECT EXISTS(SELECT 1 FROM pg_catalog.pg_namespace WHERE nspname = $1)"
}

// BuildTargetKindQuery returns a parameterized probe resolving whether a
// name exists as a cluster database, as a schema in the current database,
// or both. Scan targets: (*bool, *bool).
func BuildTargetKindQuery() string {
	return `SELECT
  EXISTS(SELECT 1 FROM pg_catalog.pg_database WHERE datname = $1),
  EXISTS(SELECT 1 FROM pg_catalog.pg_namespace WHERE nspname = $1)`
}

// infoSchemaSchemaFilterValuePattern extracts the literal value of a
// TABLE_SCHEMA = 'v' filter (before it gets rewritten to the PG schema).
var infoSchemaSchemaFilterValuePattern = regexp.MustCompile(`(?i)\b` + "`?" + `TABLE_SCHEMA` + "`?" + `\s*=\s*['"` + "`" + `]([^'"` + "`" + `]*)['"` + "`" + `]`)

// ExtractInfoSchemaSchemaFilterValue returns the TABLE_SCHEMA filter value
// of an information_schema query, or "" when the query has no such filter.
func ExtractInfoSchemaSchemaFilterValue(query string) (string, bool) {
	m := infoSchemaSchemaFilterValuePattern.FindStringSubmatch(query)
	if m == nil {
		return "", false
	}
	return m[1], true
}

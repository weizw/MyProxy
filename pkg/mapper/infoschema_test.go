package mapper

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// ---------- IsInformationSchemaQuery ----------

func TestIsInformationSchemaQuery(t *testing.T) {
	testCases := []struct {
		name  string
		query string
		want  bool
	}{
		{"plain select", "SELECT * FROM information_schema.ENGINES", true},
		{"lowercase schema", "SELECT * FROM information_schema.tables", true},
		{"uppercase everything", "SELECT * FROM INFORMATION_SCHEMA.COLUMNS WHERE TABLE_NAME='x'", true},
		{"backticked", "SELECT * FROM `information_schema`.`TABLES`", true},
		{"backticked schema only", "SELECT * FROM `information_schema`.TABLES", true},
		{"with where", "SELECT TABLE_NAME FROM information_schema.TABLES WHERE TABLE_SCHEMA='public'", true},
		{"joins other table", "SELECT * FROM information_schema.TABLES t JOIN pg_catalog.pg_class c ON true", true},
		{"pg_catalog not info_schema", "SELECT * FROM pg_catalog.pg_tables", false},
		{"user table", "SELECT * FROM users", false},
		{"show command", "SHOW TABLES", false},
		{"string literal not a reference", "SELECT * FROM t WHERE note = 'information_schema.ENGINES'", false},
		{"column named like schema", "SELECT information_schema FROM t", false},
		{"empty query", "", false},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, IsInformationSchemaQuery(tc.query))
		})
	}
}

// ---------- buildInfoSchemaSQL: table detection & fallback ----------

func TestBuildInfoSchemaSQL_NotHandledForRegularQueries(t *testing.T) {
	_, _, handled := buildInfoSchemaSQL("SELECT * FROM users")
	assert.False(t, handled)
}

func TestBuildInfoSchemaSQL_Engines(t *testing.T) {
	// Navicat queries this on connect / table designer; must never hit PostgreSQL
	// (which has no ENGINES relation -> error 1146 surfaced to the client).
	pgSQL, args, handled := buildInfoSchemaSQL("SELECT * FROM information_schema.ENGINES")
	require.True(t, handled)
	assert.Empty(t, args)
	assert.Contains(t, pgSQL, `AS "Engine"`)
	assert.Contains(t, pgSQL, `AS "Support"`)
	assert.Contains(t, pgSQL, `AS "Comment"`)
	assert.Contains(t, pgSQL, `AS "Transactions"`)
	assert.Contains(t, pgSQL, `AS "XA"`)
	assert.Contains(t, pgSQL, `AS "Savepoints"`)
	assert.Contains(t, pgSQL, "InnoDB")
	assert.Contains(t, pgSQL, "DEFAULT")
}

func TestBuildInfoSchemaSQL_UnknownTableFallsBackToEmptyResult(t *testing.T) {
	// Any unmodeled information_schema table must degrade to an empty result
	// instead of reaching PostgreSQL and failing with 1146.
	pgSQL, args, handled := buildInfoSchemaSQL("SELECT * FROM information_schema.PLUGINS")
	require.True(t, handled)
	assert.Empty(t, args)
	assert.Contains(t, pgSQL, "false")
}

// ---------- buildInfoSchemaSQL: mapped catalog tables ----------

func TestBuildInfoSchemaSQL_Tables_NoFilter(t *testing.T) {
	pgSQL, args, handled := buildInfoSchemaSQL("SELECT * FROM information_schema.TABLES")
	require.True(t, handled)
	assert.Empty(t, args)
	for _, col := range []string{"TABLE_CATALOG", "TABLE_SCHEMA", "TABLE_NAME", "TABLE_TYPE", "ENGINE", "TABLE_ROWS", "TABLE_COLLATION"} {
		assert.Contains(t, pgSQL, `AS "`+col+`"`, "missing MySQL column alias %s", col)
	}
	// PostgreSQL catalog query, ENGINE is synthesized as a constant.
	assert.Contains(t, pgSQL, "pg_catalog.pg_class")
}

func TestBuildInfoSchemaSQL_Tables_SchemaEqualityFilter(t *testing.T) {
	pgSQL, args, handled := buildInfoSchemaSQL(
		"SELECT * FROM information_schema.TABLES WHERE TABLE_SCHEMA='public'")
	require.True(t, handled)
	require.Len(t, args, 1)
	assert.Equal(t, "public", args[0])
	assert.Contains(t, pgSQL, "$1")
}

func TestBuildInfoSchemaSQL_Tables_SchemaDatabaseFunction(t *testing.T) {
	// Navicat uses TABLE_SCHEMA = DATABASE() to scope to the current schema.
	pgSQL, args, handled := buildInfoSchemaSQL(
		"SELECT * FROM information_schema.TABLES WHERE TABLE_SCHEMA = DATABASE()")
	require.True(t, handled)
	assert.Empty(t, args)
	assert.Contains(t, pgSQL, "current_schema()")
}

func TestBuildInfoSchemaSQL_Tables_SchemaAndNameFilters(t *testing.T) {
	pgSQL, args, handled := buildInfoSchemaSQL(
		"SELECT * FROM information_schema.TABLES WHERE TABLE_SCHEMA='public' AND TABLE_NAME='users'")
	require.True(t, handled)
	require.Len(t, args, 2)
	assert.Equal(t, "public", args[0])
	assert.Equal(t, "users", args[1])
	assert.Contains(t, pgSQL, "$1")
	assert.Contains(t, pgSQL, "$2")
}

func TestBuildInfoSchemaSQL_Tables_LikeFilter(t *testing.T) {
	pgSQL, args, handled := buildInfoSchemaSQL(
		"SELECT * FROM information_schema.TABLES WHERE TABLE_NAME LIKE 'user%'")
	require.True(t, handled)
	require.Len(t, args, 1)
	assert.Equal(t, "user%", args[0])
	assert.Contains(t, pgSQL, "LIKE")
	assert.Contains(t, pgSQL, "$1")
}

func TestBuildInfoSchemaSQL_Schemata(t *testing.T) {
	pgSQL, _, handled := buildInfoSchemaSQL("SELECT * FROM information_schema.SCHEMATA")
	require.True(t, handled)
	assert.Contains(t, pgSQL, `AS "SCHEMA_NAME"`)
	// System schemas must be hidden from MySQL clients.
	assert.Contains(t, pgSQL, "pg_catalog")
}

func TestBuildInfoSchemaSQL_Columns_WithFilters(t *testing.T) {
	pgSQL, args, handled := buildInfoSchemaSQL(
		"SELECT * FROM information_schema.COLUMNS WHERE TABLE_SCHEMA='public' AND TABLE_NAME='users'")
	require.True(t, handled)
	require.Len(t, args, 2)
	assert.Equal(t, "public", args[0])
	assert.Equal(t, "users", args[1])
	for _, col := range []string{"TABLE_SCHEMA", "TABLE_NAME", "COLUMN_NAME", "ORDINAL_POSITION", "COLUMN_DEFAULT", "IS_NULLABLE", "DATA_TYPE", "COLUMN_KEY", "EXTRA"} {
		assert.Contains(t, pgSQL, `AS "`+col+`"`, "missing MySQL column alias %s", col)
	}
}

func TestBuildInfoSchemaSQL_Statistics_WithFilters(t *testing.T) {
	pgSQL, args, handled := buildInfoSchemaSQL(
		"SELECT * FROM information_schema.STATISTICS WHERE TABLE_SCHEMA='public' AND TABLE_NAME='users'")
	require.True(t, handled)
	require.Len(t, args, 2)
	for _, col := range []string{"TABLE_NAME", "NON_UNIQUE", "INDEX_NAME", "SEQ_IN_INDEX", "COLUMN_NAME", "INDEX_TYPE"} {
		assert.Contains(t, pgSQL, `AS "`+col+`"`, "missing MySQL column alias %s", col)
	}
}

func TestBuildInfoSchemaSQL_KeyColumnUsage(t *testing.T) {
	pgSQL, _, handled := buildInfoSchemaSQL("SELECT * FROM information_schema.KEY_COLUMN_USAGE")
	require.True(t, handled)
	for _, col := range []string{"CONSTRAINT_NAME", "TABLE_SCHEMA", "TABLE_NAME", "COLUMN_NAME", "REFERENCED_TABLE_NAME", "REFERENCED_COLUMN_NAME"} {
		assert.Contains(t, pgSQL, `AS "`+col+`"`, "missing MySQL column alias %s", col)
	}
}

// ---------- quoting / casing robustness ----------

func TestBuildInfoSchemaSQL_QuotedFilterValues(t *testing.T) {
	// Double-quoted and backticked filter values must be extracted the same way.
	for _, q := range []struct {
		name  string
		query string
	}{
		{"double quotes", "SELECT * FROM information_schema.TABLES WHERE TABLE_SCHEMA = \"public\""},
		{"backticks", "SELECT * FROM information_schema.TABLES WHERE TABLE_SCHEMA = `public`"},
		{"no spaces around =", "SELECT * FROM information_schema.TABLES WHERE TABLE_SCHEMA='public'"},
	} {
		t.Run(q.name, func(t *testing.T) {
			pgSQL, args, handled := buildInfoSchemaSQL(q.query)
			require.True(t, handled)
			require.Len(t, args, 1)
			assert.Equal(t, "public", args[0])
			assert.Contains(t, pgSQL, "$1")
		})
	}
}

func TestBuildInfoSchemaSQL_QueriesSelectSpecificColumns(t *testing.T) {
	// Clients rarely SELECT *; the interception must not depend on it.
	pgSQL, _, handled := buildInfoSchemaSQL("SELECT ENGINE FROM information_schema.ENGINES")
	require.True(t, handled)
	assert.True(t, strings.Contains(pgSQL, `AS "Engine"`))
}

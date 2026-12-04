package mapper

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// ---------- ResolveDatabaseTargetDecision ----------
//
// A MySQL "database" name maps to a PostgreSQL target:
//   1. "db.schema"  → that exact (database, schema)
//   2. a pg_database name → (name, public)
//   3. a schema in the current database → (current, name)
//   4. otherwise unknown

func TestResolveDatabaseTargetDecision(t *testing.T) {
	currentDB := "td_merchant"

	testCases := []struct {
		name        string
		target      string
		isDatabase  bool
		isSchema    bool
		wantDB      string
		wantSchema  string
		wantOK      bool
	}{
		{"database name maps to public", "td_merchant", true, false, "td_merchant", "public", true},
		{"other database", "nacos", true, false, "nacos", "public", true},
		{"database wins over schema with same name", "dup", true, true, "dup", "public", true},
		{"schema in current database", "public", false, true, currentDB, "public", true},
		{"custom schema in current database", "auditx", false, true, currentDB, "auditx", true},
		{"db.schema explicit", "nacos.public", false, false, "nacos", "public", true},
		{"db.schema custom", "td_merchant.myschema", false, false, "td_merchant", "myschema", true},
		{"unknown name", "nope", false, false, "", "", false},
		{"hidden def never resolves", "def", false, true, "", "", false},
		{"empty name", "", false, false, "", "", false},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			db, schema, ok := ResolveDatabaseTargetDecision(tc.target, currentDB, tc.isDatabase, tc.isSchema)
			assert.Equal(t, tc.wantOK, ok)
			if tc.wantOK {
				assert.Equal(t, tc.wantDB, db)
				assert.Equal(t, tc.wantSchema, schema)
			}
		})
	}
}

// ---------- hidden PG-level databases ----------

func TestIsHiddenPGDatabase(t *testing.T) {
	for _, name := range []string{"template0", "template1", "postgres", "vastbase", "TEMPLATE0"} {
		assert.True(t, IsHiddenPGDatabase(name), "%s must be hidden", name)
	}
	for _, name := range []string{"td_merchant", "nacos", "azkaban", "", "postgresqlx"} {
		assert.False(t, IsHiddenPGDatabase(name), "%s must be visible", name)
	}
}

func TestShowDatabasesSQLListsClusterDatabases(t *testing.T) {
	// SHOW DATABASES must list every business database in the PG cluster so
	// a single proxy instance can serve all of them (each MySQL database =
	// one PG database, defaulting to its public schema).
	sql := ShowDatabasesSQL()
	require.True(t, strings.Contains(sql, "pg_catalog.pg_database"))
	require.True(t, strings.Contains(sql, "datallowconn"))
	for _, want := range []string{"'template0'", "'template1'", "'postgres'", "'vastbase'"} {
		assert.Contains(t, sql, want, "must hide %s", want)
	}
	assert.Contains(t, sql, `AS "Database"`)
}

func TestSchemataSQLListsClusterDatabases(t *testing.T) {
	// information_schema.SCHEMATA mirrors SHOW DATABASES: cluster
	// databases, not schemas, so tree views built from SCHEMATA see the
	// same database list as SHOW DATABASES.
	pgSQL, args, handled := buildInfoSchemaSQL("SELECT * FROM information_schema.SCHEMATA")
	require.True(t, handled)
	assert.Empty(t, args)
	assert.Contains(t, pgSQL, "pg_catalog.pg_database")
	assert.Contains(t, pgSQL, "datallowconn")
	assert.Contains(t, pgSQL, "'template0'")
	assert.Contains(t, pgSQL, `AS "SCHEMA_NAME"`)
}

func TestColumnsSQLMapsByteaToMySQLBlob(t *testing.T) {
	// Columns migrated from MySQL BINARY(16)/BLOB live in PG bytea, but a
	// raw 'bytea' type name is unknown to MySQL clients: report the MySQL
	// type 'blob' in DATA_TYPE and COLUMN_TYPE (matching SHOW COLUMNS).
	pgSQL, _, handled := buildInfoSchemaSQL(
		"SELECT * FROM information_schema.COLUMNS WHERE TABLE_SCHEMA='public' AND TABLE_NAME='users'")
	require.True(t, handled)
	assert.Contains(t, pgSQL, `WHEN 'bytea' THEN 'blob'`)
}

// ---------- buildShowTablesSQL with (mysqlDB, pgSchema) ----------

func TestBuildShowTablesSQL_SeparatesHeaderAndSchema(t *testing.T) {
	// USE td_merchant maps to (database=td_merchant, schema=public):
	// the column header must carry the MySQL database name while the
	// filter uses the PostgreSQL schema.
	query, args, handled := buildShowTablesSQL("SHOW FULL TABLES WHERE Table_type != 'VIEW'", "td_merchant", "public")
	require.True(t, handled)
	require.Len(t, args, 2)
	assert.Equal(t, "public", args[0])
	assert.Contains(t, query, `AS "Tables_in_td_merchant"`)
	assert.Contains(t, query, `n.nspname = $1`)

	// Custom schema keeps its own name in the filter.
	query, args, handled = buildShowTablesSQL("SHOW FULL TABLES FROM mydb", "mydb", "custom_schema")
	require.True(t, handled)
	require.Len(t, args, 1)
	assert.Equal(t, "custom_schema", args[0])
	assert.Contains(t, query, `AS "Tables_in_mydb"`)
}

func TestBuildShowTableStatusSQL_SeparatesHeaderAndSchema(t *testing.T) {
	query, args, handled := buildShowTableStatusSQL("SHOW TABLE STATUS", "public")
	require.True(t, handled)
	require.Len(t, args, 1)
	assert.Equal(t, "public", args[0])
	assert.Contains(t, query, `AS "Name"`)
}

// ---------- information_schema TABLE_SCHEMA normalization ----------

func TestNormalizeInfoSchemaSchemaFilter(t *testing.T) {
	// A client filters metadata by the MySQL database name it selected
	// (e.g. TABLE_SCHEMA='td_merchant'), but the emulation runs on the
	// PG catalog where the schema is 'public'. The handler resolves the
	// name and rewrites the literal before the mapper sees the query.
	rewritten, changed := NormalizeInfoSchemaSchemaFilter(
		"SELECT * FROM information_schema.TABLES WHERE TABLE_SCHEMA='td_merchant'", "public")
	require.True(t, changed)
	assert.Contains(t, rewritten, "TABLE_SCHEMA='public'")
	assert.NotContains(t, rewritten, "td_merchant")

	// DATABASE() form
	rewritten, changed = NormalizeInfoSchemaSchemaFilter(
		"SELECT * FROM information_schema.TABLES WHERE TABLE_SCHEMA = DATABASE()", "public")
	require.True(t, changed)
	assert.Contains(t, rewritten, "TABLE_SCHEMA='public'")

	// No WHERE at all: unchanged
	rewritten, changed = NormalizeInfoSchemaSchemaFilter(
		"SELECT * FROM information_schema.TABLES", "public")
	assert.False(t, changed)
	assert.Equal(t, "SELECT * FROM information_schema.TABLES", rewritten)

	// Double-quoted value
	rewritten, changed = NormalizeInfoSchemaSchemaFilter(
		"SELECT * FROM information_schema.COLUMNS WHERE TABLE_SCHEMA = \"td_merchant\"", "public")
	require.True(t, changed)
	assert.Contains(t, rewritten, "TABLE_SCHEMA='public'")
}

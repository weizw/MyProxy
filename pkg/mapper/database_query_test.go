package mapper

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// GUI clients determine the current database with SELECT DATABASE().
// Previously this was forwarded to PostgreSQL/Vastbase unintercepted, and
// Vastbase's MySQL-compat layer answered with its own default ("def"),
// which Navicat then adopted as the current database.

func TestParseSelectDatabaseQuery(t *testing.T) {
	testCases := []struct {
		name      string
		query     string
		handled   bool
		wantFunc  string
		wantAlias string
	}{
		{"plain DATABASE()", "SELECT DATABASE()", true, "DATABASE", ""},
		{"plain SCHEMA()", "SELECT SCHEMA()", true, "SCHEMA", ""},
		{"lowercase", "select database()", true, "DATABASE", ""},
		{"trailing semicolon", "SELECT DATABASE();", true, "DATABASE", ""},
		{"with AS alias", "SELECT DATABASE() AS db", true, "DATABASE", "db"},
		{"with backticked alias", "SELECT DATABASE() AS `db`", true, "DATABASE", "db"},
		{"SCHEMA with alias", "select schema() as cur", true, "SCHEMA", "cur"},
		{"arbitrary whitespace", "  SELECT   DATABASE ( )  ", true, "DATABASE", ""},
		{"regular select not matched", "SELECT * FROM users", false, "", ""},
		{"system variable not matched", "SELECT @@version", false, "", ""},
		{"database() inside larger query", "SELECT id, DATABASE() FROM t", false, "", ""},
		{"non select statement", "SHOW DATABASES", false, "", ""},
		{"empty", "", false, "", ""},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			fn, alias, handled := ParseSelectDatabaseQuery(tc.query)
			assert.Equal(t, tc.handled, handled)
			if tc.handled {
				assert.Equal(t, tc.wantFunc, fn)
				assert.Equal(t, tc.wantAlias, alias)
			}
		})
	}
}

// ---------- USE <db> helpers ----------

func TestQuotePGIdent(t *testing.T) {
	assert.Equal(t, `"public"`, QuotePGIdent("public"))
	assert.Equal(t, `"a""b"`, QuotePGIdent(`a"b`))
	assert.Equal(t, `"my db"`, QuotePGIdent("my db"))
}

func TestBuildUseSearchPathSQL(t *testing.T) {
	// Must be a quoted identifier: an unquoted SET search_path TO <name>
	// allows SQL injection from the client and breaks names with spaces.
	assert.Equal(t, `SET search_path TO "mydb"`, BuildUseSearchPathSQL("mydb"))
	assert.Equal(t, `SET search_path TO "we""ird"`, BuildUseSearchPathSQL(`we"ird`))
}

func TestBuildSchemaExistsQuery(t *testing.T) {
	assert.Equal(t,
		"SELECT EXISTS(SELECT 1 FROM pg_catalog.pg_namespace WHERE nspname = $1)",
		BuildSchemaExistsQuery())
}

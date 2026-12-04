package mapper

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// mysql-connector-java issues a multi-variable handshake query on every
// connect:
//
//	/* mysql-connector-java-8.0.21 ... */SELECT @@session.auto_increment_increment AS auto_increment_increment, @@character_set_client AS character_set_client, ... , @@wait_timeout AS wait_timeout
//
// Forwarding it to PostgreSQL fails with 42P01 (the @@session. qualifier is
// parsed as a table reference), which broke every JDBC connection in a
// retry loop. The proxy must answer it from the variable mapping table.

func TestParseSelectVariableList_JDBCHandshake(t *testing.T) {
	q := "/* mysql-connector-java-8.0.21 (Revision: 33f65445a1bcc544eb0120491926484da168f199) */SELECT  @@session.auto_increment_increment AS auto_increment_increment, @@character_set_client AS character_set_client, @@wait_timeout AS wait_timeout"

	items := ParseSelectVariableList(q)
	require.Len(t, items, 3)

	assert.Equal(t, "auto_increment_increment", items[0].Name)
	assert.Equal(t, "auto_increment_increment", items[0].Alias)
	assert.False(t, items[0].IsGlobal)

	assert.Equal(t, "character_set_client", items[1].Name)
	assert.Equal(t, "character_set_client", items[1].Alias)

	assert.Equal(t, "wait_timeout", items[2].Name)
}

func TestParseSelectVariableList_Forms(t *testing.T) {
	testCases := []struct {
		name  string
		query string
		want  []SelectVariableItem
	}{
		{
			name:  "single variable no alias",
			query: "SELECT @@version",
			want:  []SelectVariableItem{{Name: "version"}},
		},
		{
			name:  "single variable with alias",
			query: "SELECT @@version_comment AS vc",
			want:  []SelectVariableItem{{Name: "version_comment", Alias: "vc"}},
		},
		{
			name:  "global scope",
			query: "SELECT @@GLOBAL.autocommit AS ac",
			want:  []SelectVariableItem{{Name: "autocommit", Alias: "ac", IsGlobal: true}},
		},
		{
			name:  "lowercase everything with semicolon",
			query: "select @@session.transaction_read_only as tro;",
			want:  []SelectVariableItem{{Name: "transaction_read_only", Alias: "tro"}},
		},
		{
			name:  "lowercase as keyword",
			query: "SELECT @@sql_mode as mode",
			want:  []SelectVariableItem{{Name: "sql_mode", Alias: "mode"}},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			items := ParseSelectVariableList(tc.query)
			require.Equal(t, tc.want, items)
		})
	}
}

func TestParseSelectVariableList_RejectsOtherStatements(t *testing.T) {
	for _, q := range []string{
		"SELECT 1, @@version",                // mixed with plain expression
		"SELECT @@version, 1",                // mixed with plain expression
		"SELECT @@version FROM t",            // FROM clause (3-token item is 'version FROM t' -> invalid)
		"SET @@version = 1",                  // not a SELECT
		"SHOW VARIABLES",                     // not a SELECT
		"SELECT @@a AS x, @@b AS",            // truncated alias
		"",                                   // empty
	} {
		assert.Nil(t, ParseSelectVariableList(q), "%q must not parse", q)
	}
}

func TestJDBCRequiredVariablesHaveValues(t *testing.T) {
	// Every variable of the connector handshake must resolve without
	// touching PostgreSQL (static or PG-mapped), or JDBC connection setup
	// fails.
	for name, want := range map[string]string{
		"auto_increment_increment": "1",
		"character_set_client":     "utf8mb4",
		"character_set_connection": "utf8mb4",
		"character_set_results":    "utf8mb4",
		"character_set_server":     "utf8mb4",
		"collation_server":         "utf8mb4_general_ci",
		"collation_connection":     "utf8mb4_general_ci",
		"init_connect":             "",
		"interactive_timeout":      "28800",
		"license":                  "GPL",
		"lower_case_table_names":   "1",
		"max_allowed_packet":       "67108864",
		"net_write_timeout":        "60",
		"net_read_timeout":         "30",
		"performance_schema":       "0",
		"sql_mode":                 "TRADITIONAL",
		"system_time_zone":         "UTC",
		"time_zone":                "SYSTEM",
		"wait_timeout":             "28800",
	} {
		m, ok := GetVarMapping(name)
		require.True(t, ok, "%s must be mapped for JDBC handshake", name)
		if want != "" {
			assert.Equal(t, want, m.StaticValue, "%s", name)
		}
	}

	// transaction_isolation is answered from the live PG setting.
	m, ok := GetVarMapping("transaction_isolation")
	require.True(t, ok)
	assert.Equal(t, "transaction_isolation", m.PGVar)
	require.NotNil(t, m.Reverse)
	assert.Equal(t, "READ-COMMITTED", m.Reverse("read committed"))
	assert.Equal(t, "SERIALIZABLE", m.Reverse("serializable"))

	m, ok = GetVarMapping("transaction_read_only")
	require.True(t, ok)
	require.NotNil(t, m.Reverse)
	assert.Equal(t, "1", m.Reverse("on"))
	assert.Equal(t, "0", m.Reverse("off"))
}

func TestVersionOverrideMatchesHandshake(t *testing.T) {
	// main.go sets this override from server.mysql_version at startup so
	// @@version answers with the same version as the handshake packet.
	// Previously it returned the PostgreSQL version + "-MyProxy", a format
	// clients cannot parse as a MySQL version.
	SetInternalVar("version", "5.7.42")

	value, found, err := GetMySQLVarValue(context.Background(), nil, "version")
	require.NoError(t, err)
	assert.True(t, found)
	assert.Equal(t, "5.7.42", value)
}

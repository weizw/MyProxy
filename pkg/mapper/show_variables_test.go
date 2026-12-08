package mapper

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Connector/J prefixes every query with a /* mysql-connector-java ... */
// comment. All statement-type dispatch in the proxy is prefix-based
// (IsShowStatement etc.), so an unstripped comment lets SHOW/SET/USE fall
// through to the rewriter and hit PostgreSQL as-is — observed live as
// `syntax error at or near "VARIABLES"` from Connector/J 5.1's
// loadServerVariables.

func TestStripLeadingComments(t *testing.T) {
	testCases := []struct {
		name string
		in   string
		want string
	}{
		{
			"no comment",
			"SHOW VARIABLES",
			"SHOW VARIABLES",
		},
		{
			"connector style comment",
			"/* mysql-connector-java (5.1.28) */SHOW SESSION VARIABLES",
			"SHOW SESSION VARIABLES",
		},
		{
			"comment with space before statement",
			"/* c */ SHOW VARIABLES",
			"SHOW VARIABLES",
		},
		{
			"multiple comments",
			"/* a *//* b */ SELECT 1",
			"SELECT 1",
		},
		{
			"multiline comment",
			"/*\n * mysql-connector-java\n */\nSET NAMES utf8",
			"SET NAMES utf8",
		},
		{
			"unterminated comment left intact",
			"/* broken SHOW VARIABLES",
			"/* broken SHOW VARIABLES",
		},
		{
			"comment in middle untouched",
			"SELECT 1 /* trailing */",
			"SELECT 1 /* trailing */",
		},
		{
			"empty",
			"",
			"",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, StripLeadingComments(tc.in))
		})
	}
}

// SHOW VARIABLES feeds Connector/J's loadServerVariables: the driver parses
// the full result into a map and later reads many keys by name (sql_mode,
// tx_isolation, max_allowed_packet, sql_auto_is_null, ...). The version row
// must be the configured MySQL version, never PostgreSQL's version() —
// Connector/J 5.1 parses it as a MySQL version string and dies on
// "PostgreSQL 13.x on ...".

func TestBuildShowVariablesSQL(t *testing.T) {
	query, args := BuildShowVariablesSQL("5.7.42")

	require.Len(t, args, 1)
	assert.Equal(t, "5.7.42", args[0])

	required := []string{
		"version",
		"version_comment",
		"version_compile_machine",
		"version_compile_os",
		"protocol_version",
		"autocommit",
		"auto_increment_increment",
		"auto_increment_offset",
		"character_set_client",
		"character_set_connection",
		"character_set_results",
		"character_set_server",
		"collation_connection",
		"collation_server",
		"init_connect",
		"interactive_timeout",
		"wait_timeout",
		"net_read_timeout",
		"net_write_timeout",
		"license",
		"lower_case_table_names",
		"max_allowed_packet",
		"net_buffer_length",
		"have_query_cache",
		"sql_auto_is_null",
		"sql_mode",
		"system_time_zone",
		"time_zone",
		"transaction_isolation",
		"tx_isolation",
		"have_ssl",
		"default_storage_engine",
	}
	for _, name := range required {
		assert.Contains(t, query, "'"+name+"'")
	}

	// The version value must be bind parameter $1, not a literal or
	// PostgreSQL's version().
	assert.Contains(t, query, "$1")
	assert.NotContains(t, strings.ToUpper(query), "VERSION()")
}

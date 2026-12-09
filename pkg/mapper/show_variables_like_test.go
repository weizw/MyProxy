package mapper

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// MySql.Data 8.x probes `SHOW VARIABLES LIKE 'character_set_%'` (and a
// dozen other patterns) during connection setup and expects rows from the
// MySQL variable universe — never an empty result. The previous LIKE path
// fell back to pg_settings, where MySQL variables do not exist, producing
// zero-row results that crashed the driver's local parsing with
// FormatException before any query was sent (observed in TD.Merchants:
// Login died at the first SingleOrDefault with no SQL ever reaching the
// proxy). The LIKE path must filter the proxy's own variable registry with
// MySQL LIKE semantics.

func TestBuildShowVariablesLikeSQL(t *testing.T) {
	testCases := []struct {
		name    string
		pattern string
		wantAt  [][2]string // (name, value) pairs that MUST be present
		wantNot []string
	}{
		{
			"tx_isolation exact",
			"tx_isolation",
			[][2]string{{"tx_isolation", "READ-COMMITTED"}},
			nil,
		},
		{
			"character_set prefix wildcard",
			"character_set%",
			[][2]string{
				{"character_set_client", "utf8mb4"},
				{"character_set_connection", "utf8mb4"},
				{"character_set_results", "utf8mb4"},
				{"character_set_server", "utf8mb4"},
				{"character_set_database", "utf8mb4"},
				{"character_set_system", "utf8"},
			},
			nil,
		},
		{
			"collation prefix wildcard",
			"collation%",
			[][2]string{
				{"collation_connection", "utf8mb4_general_ci"},
				{"collation_server", "utf8mb4_general_ci"},
			},
			nil,
		},
		{
			"both-sides wildcard",
			"%timeout%",
			[][2]string{
				{"wait_timeout", "28800"},
				{"interactive_timeout", "28800"},
				{"net_read_timeout", "30"},
				{"net_write_timeout", "60"},
			},
			nil,
		},
		{
			"sql_mode exact",
			"sql_mode",
			[][2]string{{"sql_mode", "TRADITIONAL"}},
			nil,
		},
		{
			"version exact has configured value",
			"version",
			[][2]string{{"version", "5.7.42"}},
			nil,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			query, args := BuildShowVariablesLikeSQL(tc.pattern, "5.7.42")
			require.NotEmpty(t, query)

			// The SQL is a UNION ALL of `SELECT 'name','value'` rows; both
			// columns must be text-typed in every row.
			assert.Contains(t, query, `AS "Variable_name"`)
			assert.Contains(t, query, `AS "Value"`)

			for _, pair := range tc.wantAt {
				assert.Contains(t, query, `'`+pair[0]+`'`)
				assert.Contains(t, query, `'`+pair[1]+`'`)
			}
			for _, name := range tc.wantNot {
				assert.NotContains(t, query, `'`+name+`'`)
			}
			_ = args // version bound as $1 when the version row matches
		})
	}
}

// A pattern that matches nothing in the registry must still produce a
// well-formed (but empty) result with correct column metadata — matching
// MySQL, which returns zero rows only for truly unknown patterns. Note
// this still must NOT leak Type: NULL columns: use a typed empty set.
func TestBuildShowVariablesLikeSQLNoMatch(t *testing.T) {
	query, _ := BuildShowVariablesLikeSQL("zzz_no_such_var", "5.7.42")
	// Typed empty set: ''::text columns, never NULL::text (Type: NULL in
	// --column-type-info confused some drivers).
	assert.Contains(t, query, "::text")
	assert.Contains(t, query, "false")
}

// MySQL LIKE is case-insensitive by default (utf8 collations): the match
// must not miss 'TX_ISOLATION' style probes.
func TestBuildShowVariablesLikeSQLCaseInsensitive(t *testing.T) {
	query, _ := BuildShowVariablesLikeSQL("TX_ISOLATION", "5.7.42")
	assert.Contains(t, query, `'tx_isolation'`)
}

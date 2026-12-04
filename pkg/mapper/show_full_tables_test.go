package mapper

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// buildShowTablesSQL must accept every SHOW [FULL] TABLES variant that GUI
// clients issue. Navicat expands a database node with exactly:
//
//	SHOW FULL TABLES WHERE Table_type != 'VIEW'
//
// which previously fell through the SHOW dispatcher and reached the client
// as MySQL error 1105 ("unsupported SHOW command"), leaving the database
// node empty in the GUI.

func TestBuildShowTablesSQL_PlainUsesCurrentSchema(t *testing.T) {
	query, args, handled := buildShowTablesSQL("SHOW TABLES", "", "public")
	require.True(t, handled)
	require.Len(t, args, 1)
	assert.Equal(t, "public", args[0])
	// MySQL headers the column Tables_in_<current database>.
	assert.Contains(t, query, `AS "Tables_in_public"`)
	// Non-FULL result has only the name column in the outer select list.
	assert.Contains(t, query, `SELECT t."Tables_in_public" FROM (`)
	assert.NotContains(t, query, `SELECT t."Tables_in_public", t."Table_type" FROM (`)
}

func TestBuildShowTablesSQL_FullTablesWithoutFilter(t *testing.T) {
	query, args, handled := buildShowTablesSQL("SHOW FULL TABLES", "td_merchant", "td_merchant")
	require.True(t, handled)
	require.Len(t, args, 1)
	assert.Equal(t, "td_merchant", args[0])
	assert.Contains(t, query, `SELECT t."Tables_in_td_merchant", t."Table_type" FROM (`)
	assert.Contains(t, query, `AS "Table_type"`)
	assert.Contains(t, query, "BASE TABLE")
	assert.Contains(t, query, "VIEW")
}

func TestBuildShowTablesSQL_NavicatExpandCommand(t *testing.T) {
	// The exact command Navicat issues when expanding a database node.
	query, args, handled := buildShowTablesSQL("SHOW FULL TABLES WHERE Table_type != 'VIEW'", "td_merchant", "td_merchant")
	require.True(t, handled)
	require.Len(t, args, 2)
	assert.Equal(t, "td_merchant", args[0])
	assert.Equal(t, "VIEW", args[1])
	assert.Contains(t, query, `t."Table_type" != $2`)
}

func TestBuildShowTablesSQL_ViewOnlyFilter(t *testing.T) {
	query, args, handled := buildShowTablesSQL("SHOW FULL TABLES WHERE Table_type = 'VIEW'", "", "public")
	require.True(t, handled)
	require.Len(t, args, 2)
	assert.Equal(t, "VIEW", args[1])
	assert.Contains(t, query, `t."Table_type" = $2`)
}

func TestBuildShowTablesSQL_AltNotEqualAndCaseInsensitive(t *testing.T) {
	for _, tc := range []struct {
		name     string
		sql      string
		frag     string
		pgSchema string
	}{
		{"<> operator", "SHOW FULL TABLES FROM db1 WHERE Table_type <> 'VIEW'", `t."Table_type" <> $2`, "db1"},
		{"lowercase everything", "show full tables where table_type != 'view'", `t."Table_type" != $2`, "public"},
		{"backticked column", "SHOW FULL TABLES WHERE `Table_type` != 'VIEW'", `t."Table_type" != $2`, "public"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			query, args, handled := buildShowTablesSQL(tc.sql, "public", tc.pgSchema)
			require.True(t, handled)
			require.Len(t, args, 2)
			assert.Contains(t, query, tc.frag)
		})
	}
}

func TestBuildShowTablesSQL_FromAndInSchema(t *testing.T) {
	for _, tc := range []struct {
		name   string
		sql    string
		schema string
	}{
		{"FROM plain", "SHOW TABLES FROM mydb", "mydb"},
		{"FROM backticked", "SHOW TABLES FROM `mydb`", "mydb"},
		{"IN plain", "SHOW FULL TABLES IN mydb", "mydb"},
		{"FROM with full", "SHOW FULL TABLES FROM mydb WHERE Table_type != 'VIEW'", "mydb"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// pgSchema simulates the handler having resolved the FROM name.
			query, args, handled := buildShowTablesSQL(tc.sql, "public", tc.schema)
			require.True(t, handled)
			require.NotEmpty(t, args)
			assert.Equal(t, tc.schema, args[0])
			assert.Contains(t, query, `AS "Tables_in_`+tc.schema+`"`)
		})
	}
}

func TestBuildShowTablesSQL_LikePattern(t *testing.T) {
	query, args, handled := buildShowTablesSQL("SHOW TABLES LIKE 'user%'", "", "public")
	require.True(t, handled)
	require.Len(t, args, 2)
	assert.Equal(t, "user%", args[1])
	assert.Contains(t, query, `LIKE $2`)
}

func TestBuildShowTablesSQL_RejectsOtherCommands(t *testing.T) {
	for _, sql := range []string{"SHOW DATABASES", "SELECT 1", "SHOW COLUMNS FROM t"} {
		_, _, handled := buildShowTablesSQL(sql, "public", "public")
		assert.False(t, handled, "%s must not be handled by buildShowTablesSQL", sql)
	}
}

func TestBuildShowTablesSQL_TrailingSemicolon(t *testing.T) {
	_, _, handled := buildShowTablesSQL("SHOW FULL TABLES WHERE Table_type != 'VIEW';", "", "public")
	assert.True(t, handled)
}

func TestSanitizeIdentHeader(t *testing.T) {
	assert.Equal(t, "Tables_in_public", sanitizeIdentHeader("Tables_in_public"))
	assert.Equal(t, "Tables_in_a_b", sanitizeIdentHeader("Tables_in_a\"b"))
	assert.Equal(t, "Tables_in__x", sanitizeIdentHeader("Tables_in_我x"))
}

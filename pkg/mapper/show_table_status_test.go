package mapper

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Navicat populates its table list (with metadata columns) via
// SHOW TABLE STATUS [FROM db]. It previously reached the dispatcher
// fallback and surfaced as MySQL error 1105.

func TestBuildShowTableStatusSQL_Plain(t *testing.T) {
	query, args, handled := buildShowTableStatusSQL("SHOW TABLE STATUS", "public")
	require.True(t, handled)
	require.Len(t, args, 1)
	assert.Equal(t, "public", args[0])

	// Full MySQL SHOW TABLE STATUS column shape (18 columns).
	for _, col := range []string{
		"Name", "Engine", "Version", "Row_format", "Rows", "Avg_row_length",
		"Data_length", "Max_data_length", "Index_length", "Data_free",
		"Auto_increment", "Create_time", "Update_time", "Check_time",
		"Collation", "Checksum", "Create_options", "Comment",
	} {
		assert.Contains(t, query, `AS "`+col+`"`, "missing MySQL column alias %s", col)
	}
	assert.Contains(t, query, "InnoDB")
	// System schemas (pg_catalog, openGauss dbe_*/cstore/...) must never
	// leak into a MySQL client's table list.
	assert.Contains(t, query, systemSchemaExclusionFrag("n.nspname"))
}

func TestBuildShowTableStatusSQL_FromSchema(t *testing.T) {
	query, args, handled := buildShowTableStatusSQL("SHOW TABLE STATUS FROM `mydb`", "public")
	require.True(t, handled)
	require.Len(t, args, 1)
	assert.Equal(t, "mydb", args[0])
	assert.Contains(t, query, "= $1")
}

func TestBuildShowTableStatusSQL_LikeFilter(t *testing.T) {
	query, args, handled := buildShowTableStatusSQL("SHOW TABLE STATUS LIKE 'user%'", "public")
	require.True(t, handled)
	require.Len(t, args, 2)
	assert.Equal(t, "user%", args[1])
	assert.Contains(t, query, "LIKE $2")
}

func TestBuildShowTableStatusSQL_TrailingSemicolonAndCase(t *testing.T) {
	_, _, handled := buildShowTableStatusSQL("show table status;", "public")
	assert.True(t, handled)
}

func TestBuildShowTableStatusSQL_RejectsOtherCommands(t *testing.T) {
	for _, sql := range []string{"SHOW TABLES", "SHOW STATUS", "SHOW TABLE STATUSX"} {
		_, _, handled := buildShowTableStatusSQL(sql, "public")
		assert.False(t, handled, "%s must not be handled", sql)
	}
}

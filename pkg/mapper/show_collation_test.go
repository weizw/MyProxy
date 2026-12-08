package mapper

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Connector/J 5.1's buildCollationMapping runs SHOW COLLATION right after
// loadServerVariables and dies if the server rejects it. The result must
// have MySQL's (Collation, Charset, Id, Default, Compiled, Sortlen) shape,
// and utf8mb4 rows are mandatory: the 5.1 driver discovers utf8mb4 support
// from this result (there is no static utf8mb4 entry in old 5.1 builds).

func TestBuildShowCollationSQL(t *testing.T) {
	query, args := BuildShowCollationSQL("")
	require.Empty(t, args)

	for _, col := range []string{"Collation", "Charset", "Id", "Default", "Compiled", "Sortlen"} {
		assert.Contains(t, query, `"`+col+`"`)
	}
	// The utf8mb4 rows must be present with their real IDs (45/46), since
	// the handshake advertises collation 45.
	assert.Contains(t, query, "'utf8mb4_general_ci'")
	assert.Contains(t, query, "'utf8mb4'")
	assert.Contains(t, query, "45")
}

func TestBuildShowCollationSQLLike(t *testing.T) {
	query, args := BuildShowCollationSQL("utf8%")
	require.Len(t, args, 1)
	assert.Equal(t, "utf8%", args[0])
	assert.Contains(t, query, "LIKE $1")
}

func TestBuildShowCharsetSQL(t *testing.T) {
	query, args := BuildShowCharsetSQL("")
	require.Empty(t, args)

	for _, col := range []string{"Charset", "Description", "Default collation", "Maxlen"} {
		assert.Contains(t, query, `"`+col+`"`)
	}
	assert.Contains(t, query, "'utf8mb4'")
	assert.Contains(t, query, "'utf8mb4_general_ci'")
}

func TestBuildShowCharsetSQLLike(t *testing.T) {
	query, args := BuildShowCharsetSQL("utf8%")
	require.Len(t, args, 1)
	assert.Equal(t, "utf8%", args[0])
	assert.Contains(t, query, "LIKE $1")
}

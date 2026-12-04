package session

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// In multi-database mode a MySQL database name (e.g. "nacos") maps to a PG
// database whose schema is "public". The schema cache must key on the
// actual PG schema — keying on the MySQL name made auto-increment
// detection miss every table, so INSERTs never got RETURNING and JDBC
// could not read generated keys.

func TestCacheSchemaName(t *testing.T) {
	s := NewSession("u", "nacos", "1.2.3.4")

	// Before the handler applies a search_path, fall back to the MySQL
	// database name (legacy single-database behavior: database=public).
	assert.Equal(t, "nacos", s.CacheSchemaName())

	s.SetPGSchema("public")
	assert.Equal(t, "public", s.CacheSchemaName())

	// USE switches to another database (still defaulting to public).
	s.Database = "td_merchant"
	s.SetPGSchema("public")
	assert.Equal(t, "public", s.CacheSchemaName())

	// A schema-style USE keeps its own schema name.
	s.SetPGSchema("myschema")
	assert.Equal(t, "myschema", s.CacheSchemaName())
}

package sqlrewrite

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// MySQL BINARY(16)/VARBINARY(n) map to PostgreSQL BYTEA, and MySQL binary
// write syntax (0x hex literals, UNHEX()) must be rewritten to PostgreSQL
// equivalents — the canonical use case is storing UUIDs in BINARY(16)
// columns (migrated to bytea) and reading them back with HEX().

// ---------- DDL type mapping ----------

func TestMySQLToPostgreSQLString_BinaryTypes(t *testing.T) {
	m := NewTypeMapper()

	testCases := []struct {
		name  string
		mysql string
		pg    string
	}{
		{"binary fixed length", "BINARY(16)", "BYTEA"},
		{"binary bare", "BINARY", "BYTEA"},
		{"varbinary", "VARBINARY(32)", "BYTEA"},
		{"varbinary bare", "VARBINARY", "BYTEA"},
		{"blob stays", "BLOB", "BYTEA"},
		{"text stays", "TEXT", "TEXT"},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.pg, m.MySQLToPostgreSQLString(tc.mysql))
		})
	}
}

// ---------- hex literal / UNHEX / HEX rewriting (PostProcess) ----------

func TestPostProcess_HexLiterals(t *testing.T) {
	g := NewPGGenerator()

	testCases := []struct {
		name string
		in   string
		want string
	}{
		{
			"insert uuid hex literal",
			`INSERT INTO t (id) VALUES (0xC3698FDB6F5B4DE5A0B0C0A82D5B7E9F)`,
			`INSERT INTO t (id) VALUES ('\xC3698FDB6F5B4DE5A0B0C0A82D5B7E9F'::bytea)`,
		},
		{
			"mixed case hex",
			`INSERT INTO t VALUES (0xAbCdEf01)`,
			`INSERT INTO t VALUES ('\xAbCdEf01'::bytea)`,
		},
		{
			"compare with hex in where",
			`SELECT * FROM t WHERE id = 0xDEADBEEF`,
			`SELECT * FROM t WHERE id = '\xDEADBEEF'::bytea`,
		},
		{
			"unhex insert",
			`INSERT INTO t (id) VALUES (UNHEX('C3698FDB6F5B4DE5'))`,
			`INSERT INTO t (id) VALUES (decode('C3698FDB6F5B4DE5', 'hex'))`,
		},
		{
			"x-quote literal (TiDB pipeline output form)",
			`INSERT INTO t (id) VALUES (x'c3698fdb6f5b4de5')`,
			`INSERT INTO t (id) VALUES ('\xc3698fdb6f5b4de5'::bytea)`,
		},
		{
			"uppercase X-quote literal",
			`SELECT * FROM t WHERE id = X'DEADBEEF'`,
			`SELECT * FROM t WHERE id = '\xDEADBEEF'::bytea`,
		},
		{
			// Regression guards: keywords ending in letters followed by
			// string literals must never be mistaken for X'hex' literals
			// (the \b before X enforces a standalone X token).
			"like with empty string",
			`SELECT count(*) FROM config_info WHERE tenant_id LIKE ''`,
			`SELECT count(*) FROM config_info WHERE tenant_id LIKE ''`,
		},
		{
			"like with pattern",
			`SELECT * FROM t WHERE name LIKE 'abc%'`,
			`SELECT * FROM t WHERE name LIKE 'abc%'`,
		},
		{
			"table-quote literal untouched",
			`SELECT * FROM t WHERE opt = TABLE'x'`,
			`SELECT * FROM t WHERE opt = TABLE'x'`,
		},
		{
			"unhex lowercase",
			`SELECT * FROM t WHERE id = unhex('deadbeef')`,
			`SELECT * FROM t WHERE id = decode('deadbeef', 'hex')`,
		},
		{
			"hex read",
			`SELECT HEX(id) FROM t`,
			`SELECT encode(id, 'hex') FROM t`,
		},
		{
			"hex lowercase read",
			`select hex(id), name from t`,
			`select encode(id, 'hex'), name from t`,
		},
		{
			"hex nested in function",
			`SELECT CONCAT(HEX(id), '') FROM t`,
			`SELECT CONCAT(encode(id, 'hex'), '') FROM t`,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, g.PostProcess(context.Background(), tc.in))
		})
	}
}

func TestPostProcess_HexLiteralsNotOverrewritten(t *testing.T) {
	g := NewPGGenerator()

	// Already-converted literals must be stable (idempotence).
	in := `INSERT INTO t VALUES ('\xC369'::bytea)`
	assert.Equal(t, in, g.PostProcess(context.Background(), in))

	// Odd digit counts are invalid MySQL hex literals: leave untouched
	// rather than corrupting them.
	assert.Equal(t, `INSERT INTO t VALUES (0x1)`, g.PostProcess(context.Background(), `INSERT INTO t VALUES (0x1)`))

	// 0x inside identifiers must not be touched.
	assert.Equal(t, `SELECT * FROM col_0xff`, g.PostProcess(context.Background(), `SELECT * FROM col_0xff`))
}

// ---------- AST-level BINARY(16) → BYTEA in CREATE TABLE ----------

func TestRewrite_CreateTableBinary(t *testing.T) {
	r := NewRewriter(true)

	sql := "CREATE TABLE `users` (`id` BINARY(16) NOT NULL PRIMARY KEY, `name` VARCHAR(50))"
	pgSQL, err := r.Rewrite(context.Background(), sql)
	require.NoError(t, err)
	assert.Contains(t, pgSQL, "BYTEA")
	assert.NotContains(t, pgSQL, "CHAR(16)")
	assert.NotContains(t, pgSQL, "BINARY")
}

func TestRewrite_InsertHexLiteral(t *testing.T) {
	r := NewRewriter(true)

	// The TiDB parser rewrites 0x... to the X'...' form (lowercased) inside
	// the AST pipeline; the final PG output is a lowercased bytea literal
	// (hex case is semantically irrelevant to PostgreSQL).
	sql := "INSERT INTO `users` (`id`, `name`) VALUES (0xC3698FDB6F5B4DE5A0B0C0A82D5B7E9F, 'abc')"
	pgSQL, err := r.Rewrite(context.Background(), sql)
	require.NoError(t, err)
	assert.Contains(t, pgSQL, `'\xc3698fdb6f5b4de5a0b0c0a82d5b7e9f'::bytea`)
	assert.NotContains(t, pgSQL, `x'c369`)
}

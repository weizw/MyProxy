package sqlrewrite

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
)

// Binary-literal rewriting and table-option removal must never touch the
// interior of string literals. nacos publishes XML config content that
// embeds hex-looking text (an Ethereum-style address
// value="0x7ef73066...") and a JDBC url fragment (charset=utf8mb4):
// rewriting the 0x inside the string injected quotes and a ::bytea cast
// mid-content (42601 syntax error), and the table-option remover deleted
// charset=utf8mb4 from inside the string — silent data corruption had the
// statement parsed.

func TestConvertBinaryLiterals_StringContentsUntouched(t *testing.T) {
	g := NewPGGenerator()

	testCases := []struct {
		name string
		in   string
		want string
	}{
		{
			"0x address inside config string (nacos publish)",
			`INSERT INTO t (content) VALUES ('<add key="CenterAccountAddr" value="0x7ef730663170bee47664bfad61372955b60d3737" />')`,
			`INSERT INTO t (content) VALUES ('<add key="CenterAccountAddr" value="0x7ef730663170bee47664bfad61372955b60d3737" />')`,
		},
		{
			"X'hex' inside string with quote doubling untouched",
			`SELECT c FROM t WHERE c = 'blob X''1F8B'' here'`,
			`SELECT c FROM t WHERE c = 'blob X''1F8B'' here'`,
		},
		{
			"UNHEX('..') mentioned inside string untouched",
			`SELECT 'use UNHEX(''deadbeef'') ok' FROM t`,
			`SELECT 'use UNHEX(''deadbeef'') ok' FROM t`,
		},
		{
			"HEX(id) mentioned inside string untouched",
			`SELECT 'HEX(id)' FROM t`,
			`SELECT 'HEX(id)' FROM t`,
		},
		{
			"string with backslash escape containing 0x untouched",
			`SELECT c FROM t WHERE c = 'it\'s 0x1234 here'`,
			`SELECT c FROM t WHERE c = 'it\'s 0x1234 here'`,
		},
		{
			"mixed: 0x inside string kept, real hex literal converted",
			`UPDATE t SET c='0x1234' WHERE id=0xDEADBEEF`,
			`UPDATE t SET c='0x1234' WHERE id='\xDEADBEEF'::bytea`,
		},
		{
			"odd-length 0x untouched (regression)",
			`INSERT INTO t VALUES (0x12345)`,
			`INSERT INTO t VALUES (0x12345)`,
		},
		{
			"0x inside identifier untouched (regression)",
			`SELECT * FROM col_0xff`,
			`SELECT * FROM col_0xff`,
		},
		{
			"hex literal still converts outside strings (regression)",
			`INSERT INTO t (id) VALUES (0xC3698FDB)`,
			`INSERT INTO t (id) VALUES ('\xC3698FDB'::bytea)`,
		},
		{
			"lowercase x-quote still converts (regression)",
			`INSERT INTO t (id) VALUES (x'c3698fdb')`,
			`INSERT INTO t (id) VALUES ('\xc3698fdb'::bytea)`,
		},
		{
			"UNHEX still converts outside strings (regression)",
			`INSERT INTO t (id) VALUES (UNHEX('C3698FDB'))`,
			`INSERT INTO t (id) VALUES (decode('C3698FDB', 'hex'))`,
		},
		{
			"lowercase hex function still converts (regression)",
			`select hex(id) from t`,
			`select encode(id, 'hex') from t`,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, g.convertBinaryLiterals(tc.in))
		})
	}
}

func TestPostProcess_TableOptionsOnlyInDDL(t *testing.T) {
	g := NewPGGenerator()

	// charset= inside a string literal must survive (nacos gateway config).
	in := `INSERT INTO t (content) VALUES ('Server=sd-mysql;Port=3306;charset=utf8mb4;UID=root')`
	assert.Equal(t, in, g.PostProcess(context.Background(), in))

	// DDL table options are still removed.
	ddl := "CREATE TABLE t (id INT) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4"
	out := g.PostProcess(context.Background(), ddl)
	assert.NotContains(t, out, "ENGINE")
	assert.NotContains(t, out, "CHARSET")
}

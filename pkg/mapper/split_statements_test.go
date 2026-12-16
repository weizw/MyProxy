package mapper

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// MySql.Data sends NPoco's Insert suffix as ONE COM_QUERY containing two
// statements: `INSERT ...;\nSELECT @@IDENTITY AS NewID`. The proxy's
// rewrite pipeline only executes the first parsed statement, silently
// dropping the second — ExecuteScalar then returned null and the caller
// crashed on long.Parse(null) (TD.Config ModuleService.Get). The entry
// point must split multi-statement queries and execute them all.

func TestSplitStatements(t *testing.T) {
	testCases := []struct {
		name string
		in   string
		want []string
	}{
		{
			"single statement untouched",
			"SELECT 1",
			[]string{"SELECT 1"},
		},
		{
			"npoco insert + identity suffix (live shape)",
			"INSERT INTO `config_module` (`a`) VALUES ('x');\nSELECT @@IDENTITY AS NewID",
			[]string{"INSERT INTO `config_module` (`a`) VALUES ('x')", "SELECT @@IDENTITY AS NewID"},
		},
		{
			"semicolon inside string literal not a splitter",
			`SELECT 'a;b' FROM t`,
			[]string{`SELECT 'a;b' FROM t`},
		},
		{
			"statement with string containing escaped quote then semicolon",
			`INSERT INTO t (a) VALUES ('x;y''z'); SELECT LAST_INSERT_ID()`,
			[]string{"INSERT INTO t (a) VALUES ('x;y''z')", "SELECT LAST_INSERT_ID()"},
		},
		{
			"trailing semicolon ignored",
			"SELECT 1;",
			[]string{"SELECT 1"},
		},
		{
			"three statements",
			"SET @a=1; SET @b=2; SELECT @a",
			[]string{"SET @a=1", "SET @b=2", "SELECT @a"},
		},
		{
			"empty input",
			"",
			nil,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, SplitStatements(tc.in))
		})
	}
}

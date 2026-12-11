package sqlrewrite

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// MySQL identifiers are case-insensitive for lookups (and with
// lower_case_table_names=1 even normalized at creation); PostgreSQL folds
// unquoted identifiers to lowercase but matches QUOTED identifiers
// case-sensitively. The TiDB RestoreSQL quotes every identifier
// ("a"."STATUS"), so a client query written with different casing than
// the stored column (a.STATUS vs stored Status) dies with
// `column "a.status" does not exist`-family errors. Restoring identifiers
// LOWERCASE makes the emitted SQL match PG's all-lowercase storage, which
// the migrated schema uses (created unquoted).

func TestRewrite_IdentifierCaseFolding(t *testing.T) {
	r := NewRewriter(true)

	testCases := []struct {
		name string
		in   string
		want string
	}{
		{
			"mixed-case column in where (TD.Merchants live shape)",
			"SELECT * FROM merchants_info WHERE merchants_info.Status = 1",
			`SELECT * FROM "merchants_info" WHERE "merchants_info"."status"=1`,
		},
		{
			"uppercase column alias",
			"SELECT AppName, CreateTime RelationTime FROM merchants_info",
			`SELECT "appname","createtime" AS "relationtime" FROM "merchants_info"`,
		},
		{
			"table and column both uppercase",
			"SELECT A.STATUS FROM T A WHERE A.ID = 1",
			`SELECT "a"."status" FROM "t" AS "a" WHERE "a"."id"=1`,
		},
		{
			"string literal contents untouched",
			"SELECT 'MixedCase Value' FROM merchants_info WHERE Status = 1",
			`SELECT 'MixedCase Value' FROM "merchants_info" WHERE "status"=1`,
		},
		{
			"column named with camelcase stays lowercase-quoted",
			"SELECT IsBindMobile, IsNeedVerifyCode FROM merchants_user",
			`SELECT "isbindmobile","isneedverifycode" FROM "merchants_user"`,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			pgSQL, err := r.Rewrite(tc.in)
			require.NoError(t, err)
			assert.Equal(t, tc.want, pgSQL)
		})
	}
}

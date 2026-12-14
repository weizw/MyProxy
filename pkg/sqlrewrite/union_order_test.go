package sqlrewrite

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// PostgreSQL accepts only bare output-column references (or ordinals) in
// the ORDER BY of a UNION/INTERSECT/EXCEPT; MySQL also allows expressions
// (TD.SDK emits `... UNION ALL ... ORDER BY CONVERT(col USING gbk) ...`).
// After the GBK rewrite the item is the expression convert_to(col,'GBK'),
// and PostgreSQL rejected it with
// `invalid UNION/INTERSECT/EXCEPT ORDER BY clause` (TD.Merchants GetApps).
// The set operation must be wrapped in a subquery so expression ORDER BY
// keeps working.

func TestPostProcess_UnionOrderByExpressionWrapped(t *testing.T) {
	g := NewPGGenerator()

	testCases := []struct {
		name string
		in   string
		want string
	}{
		{
			"expression order by after union gets wrapped",
			`SELECT "a" FROM "t1" UNION ALL SELECT "a" FROM "t2" ORDER BY convert_to("AppName", 'GBK')`,
			`SELECT * FROM (SELECT "a" FROM "t1" UNION ALL SELECT "a" FROM "t2") AS union_result ORDER BY convert_to("AppName", 'GBK')`,
		},
		{
			"limit and offset stay outside the wrapper",
			`SELECT a FROM t1 UNION ALL SELECT a FROM t2 ORDER BY convert_to("n", 'GBK') LIMIT 10 OFFSET 5`,
			`SELECT * FROM (SELECT a FROM t1 UNION ALL SELECT a FROM t2) AS union_result ORDER BY convert_to("n", 'GBK') LIMIT 10 OFFSET 5`,
		},
		{
			"bare column order by after union untouched",
			`SELECT a FROM t1 UNION ALL SELECT a FROM t2 ORDER BY a`,
			`SELECT a FROM t1 UNION ALL SELECT a FROM t2 ORDER BY a`,
		},
		{
			"ordinal order by after union untouched",
			`SELECT a FROM t1 UNION ALL SELECT a FROM t2 ORDER BY 1 desc`,
			`SELECT a FROM t1 UNION ALL SELECT a FROM t2 ORDER BY 1 desc`,
		},
		{
			"quoted column with asc untouched",
			`SELECT a FROM t1 UNION ALL SELECT a FROM t2 ORDER BY "a" ASC`,
			`SELECT a FROM t1 UNION ALL SELECT a FROM t2 ORDER BY "a" ASC`,
		},
		{
			"expression order by without union untouched",
			`SELECT * FROM t ORDER BY convert_to(x, 'GBK')`,
			`SELECT * FROM t ORDER BY convert_to(x, 'GBK')`,
		},
		{
			"union word inside string literal not a set op",
			`SELECT 'UNION ALL' AS s FROM t ORDER BY upper(s)`,
			`SELECT 'UNION ALL' AS s FROM t ORDER BY upper(s)`,
		},
		{
			"order by inside parentheses not top level",
			`SELECT * FROM (SELECT a FROM t ORDER BY a+1) u`,
			`SELECT * FROM (SELECT a FROM t ORDER BY a+1) u`,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, g.PostProcess(context.Background(), tc.in))
		})
	}
}

// Full pipeline: the live TD.Merchants GetApps shape (UNION ALL with a
// GBK expression ORDER BY) must end wrapped and converted.
func TestRewrite_UnionGBKOrderByLiveShape(t *testing.T) {
	r := NewRewriter(true)

	in := "SELECT `merchants_info`.`AppName` FROM `merchants_info` WHERE `merchants_info`.`AppId`='60900' " +
		"UNION ALL SELECT `merchants_info`.`AppName` FROM `merchants_relation` " +
		"LEFT JOIN `merchants_info` ON `merchants_info`.`AppId` = `merchants_relation`.`RelationAppId` " +
		"WHERE `merchants_relation`.`AppId`='60900' " +
		"ORDER BY CONVERT(AppName USING gbk) COLLATE gbk_chinese_ci"
	pgSQL, err := r.Rewrite(context.Background(), in)
	require.NoError(t, err)
	assert.Contains(t, pgSQL, "SELECT * FROM (")
	assert.Contains(t, pgSQL, `convert_to("AppName", 'GBK')`)
	assert.NotContains(t, pgSQL, "USING gbk")
	assert.NotContains(t, pgSQL, "gbk_chinese_ci")
	assert.NotContains(t, pgSQL, "CAST(")
}

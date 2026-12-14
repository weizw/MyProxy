package sqlrewrite

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// MySQL's Chinese-collation ordering (emitted by TD.SDK's
// ParametersList.OrderByGBK: `ORDER BY CONVERT(col USING gbk) COLLATE
// gbk_chinese_ci`) has no PostgreSQL syntax equivalent: the USING form is
// MySQL-only, and PostgreSQL's parser died at the comma in `USING gbk)`
// (observed: 1064 at the Live query from TD.Merchants GetApps).
// GBK byte order ≈ pinyin order, so the PostgreSQL equivalent is ordering
// by the GBK encoding bytes: convert_to(col, 'GBK').
//
// A bare COLLATE gbk_chinese_ci tail (without CONVERT) is equally
// MySQL-only and must be dropped.

func TestPostProcess_GBKOrderBy(t *testing.T) {
	g := NewPGGenerator()

	testCases := []struct {
		name string
		in   string
		want string
	}{
		{
			"convert-using-gbk with collate (TD.SDK OrderByGBK form)",
			`SELECT * FROM t ORDER BY CONVERT(AppName USING gbk) COLLATE gbk_chinese_ci`,
			`SELECT * FROM t ORDER BY convert_to(AppName, 'GBK')`,
		},
		{
			"desc variant",
			`SELECT * FROM t ORDER BY CONVERT(AppName USING gbk) COLLATE gbk_chinese_ci desc`,
			`SELECT * FROM t ORDER BY convert_to(AppName, 'GBK') desc`,
		},
		{
			"convert without collate",
			`SELECT * FROM t ORDER BY CONVERT(Name USING gbk)`,
			`SELECT * FROM t ORDER BY convert_to(Name, 'GBK')`,
		},
		{
			"bare collate tail dropped",
			`SELECT * FROM t ORDER BY AppName COLLATE gbk_chinese_ci`,
			`SELECT * FROM t ORDER BY AppName`,
		},
		{
			"multiple order keys, gbk among them",
			`SELECT * FROM t ORDER BY Status, CONVERT(AppName USING gbk) COLLATE gbk_chinese_ci, Id`,
			`SELECT * FROM t ORDER BY Status, convert_to(AppName, 'GBK'), Id`,
		},
		{
			"inside string untouched",
			`SELECT 'CONVERT(AppName USING gbk) doc' FROM t`,
			`SELECT 'CONVERT(AppName USING gbk) doc' FROM t`,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, g.PostProcess(context.Background(), tc.in))
		})
	}
}

// Full pipeline. The TiDB AST rewrites CONVERT(x USING gbk) into the
// CAST(x, 'gbk') comma form before PostProcess runs, and restores
// identifiers quoted — the final PG SQL must carry the convert_to form
// with the quoted identifier.
func TestRewrite_GBKOrderByLiveShape(t *testing.T) {
	r := NewRewriter(true)

	in := "SELECT * FROM merchants_info ORDER BY\nCONVERT(AppName USING gbk) COLLATE gbk_chinese_ci"
	pgSQL, err := r.Rewrite(context.Background(), in)
	require.NoError(t, err)
	assert.NotContains(t, pgSQL, "USING gbk")
	assert.NotContains(t, pgSQL, "gbk_chinese_ci")
	assert.NotContains(t, pgSQL, "CAST(")
	assert.Contains(t, pgSQL, `convert_to("AppName", 'GBK')`)
}

// PostProcess fed the AST-emitted CAST comma form directly.
func TestPostProcess_GBKCastCommaForm(t *testing.T) {
	g := NewPGGenerator()

	assert.Equal(t,
		`SELECT * FROM "merchants_info" ORDER BY convert_to("AppName", 'GBK')`,
		g.PostProcess(context.Background(), `SELECT * FROM "merchants_info" ORDER BY CAST("AppName", 'gbk')`))
}

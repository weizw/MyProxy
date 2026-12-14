package sqlrewrite

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// MySql.Data 8.x sends fully-inlined UPDATE statements over the text
// protocol with two client-side renderings the rewriter must fix (observed
// live in TD.Merchants Login, the final UPDATE):
//
//	`col` = @NULL                (a null parameter rendered as a bare @NULL)
//	`col` = timestamp('2026-12-01 15:00:45')   (DateTime parameter)
//
// MySQL accepts both; PostgreSQL rejects `@NULL` outright and parses
// `timestamp` as a type name, not a function — the syntax error surfaced
// at the string literal following it.

func TestPostProcess_BareAtNull(t *testing.T) {
	g := NewPGGenerator()

	testCases := []struct {
		name string
		in   string
		want string
	}{
		{
			"npoco update with bare @NULL (TD.Merchants Live shape)",
			`UPDATE "merchants_user" SET "WeiXinQrOpenId" = @NULL, "LoginName" = '60900', "Mobile" = @NULL WHERE "Id" = 1`,
			`UPDATE "merchants_user" SET "WeiXinQrOpenId" = NULL, "LoginName" = '60900', "Mobile" = NULL WHERE "Id" = 1`,
		},
		{
			"at-null adjacent to quote remains distinct",
			`UPDATE t SET a = @NULL, b = @NULL`,
			`UPDATE t SET a = NULL, b = NULL`,
		},
		{
			// The leading-NULL-in-VALUES → DEFAULT conversion is an
			// intentional PostProcess step (MySQL's AUTO_INCREMENT semantics:
			// NULL means "generate"; PG serial needs DEFAULT). DEFAULT is
			// semantically correct for both serial (→ nextval) and nullable
			// (→ NULL) columns.
			"insert values with @NULL becomes DEFAULT (serial semantics)",
			`INSERT INTO t (a,b) VALUES (@NULL, 'x')`,
			`INSERT INTO t (a,b) VALUES (DEFAULT, 'x')`,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, g.PostProcess(context.Background(), tc.in))
		})
	}
}

// String-literal interiors must never be rewritten (MySQL rules: \-escape
// and '' doubling), including the @NULL token.
func TestPostProcess_BareAtNullInStringsUntouched(t *testing.T) {
	g := NewPGGenerator()

	assert.Equal(t,
		`SELECT 'literal @NULL mention' FROM t`,
		g.PostProcess(context.Background(), `SELECT 'literal @NULL mention' FROM t`))
	assert.Equal(t,
		`SELECT 'a''@NULL b' FROM t`,
		g.PostProcess(context.Background(), `SELECT 'a''@NULL b' FROM t`))
}

func TestPostProcess_TimestampFuncCall(t *testing.T) {
	g := NewPGGenerator()

	testCases := []struct {
		name string
		in   string
		want string
	}{
		{
			"datetime parameter rendered as timestamp('...')",
			`UPDATE "merchants_user" SET "ValidDate" = timestamp('2036-12-01 15:00:45'), "LastTime" = timestamp('2026-12-11 14:32:12.521299') WHERE "Id" = 1`,
			`UPDATE "merchants_user" SET "ValidDate" = '2036-12-01 15:00:45'::timestamp, "LastTime" = '2026-12-11 14:32:12.521299'::timestamp WHERE "Id" = 1`,
		},
		{
			"insert values with timestamp function",
			`INSERT INTO t (a) VALUES (timestamp('2026-01-02 03:04:05'))`,
			`INSERT INTO t (a) VALUES ('2026-01-02 03:04:05'::timestamp)`,
		},
		{
			"timestamp('...') inside string untouched",
			`SELECT 'use timestamp(''2026-01-02'') ok' FROM t`,
			`SELECT 'use timestamp(''2026-01-02'') ok' FROM t`,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, g.PostProcess(context.Background(), tc.in))
		})
	}
}

// Full pipeline: the exact UPDATE shape from the live log must round-trip.
// The TiDB AST round-trip rewrites the bare @NULL token to the quoted user-
// variable form @"NULL" (exactly like @0 → @"0"), so the fix must handle
// BOTH forms — the quoted one previously slipped into convertDotNetParams
// and became an unbound $1 placeholder.
func TestRewrite_MerchantsUpdateLiveShape(t *testing.T) {
	r := NewRewriter(true)

	in := "UPDATE `merchants_user` SET `WeiXinQrOpenId` = @NULL, `ValidDate` = timestamp('2036-12-01 15:00:45') WHERE `Id` = 1"
	pgSQL, err := r.Rewrite(context.Background(), in)
	require.NoError(t, err)
	assert.NotContains(t, pgSQL, "@NULL")
	assert.NotContains(t, pgSQL, `@"NULL"`)
	assert.NotContains(t, pgSQL, "timestamp('")
	assert.Contains(t, pgSQL, "NULL")
	assert.Contains(t, pgSQL, "::timestamp")
}

// PostProcess fed the TiDB-restored quoted form directly.
func TestPostProcess_QuotedAtNullForm(t *testing.T) {
	g := NewPGGenerator()

	assert.Equal(t,
		`UPDATE "merchants_user" SET "WeiXinQrOpenId" = NULL WHERE "Id" = 1`,
		g.PostProcess(context.Background(), `UPDATE "merchants_user" SET "WeiXinQrOpenId" = @"NULL" WHERE "Id" = 1`))

	// A quoted parameter named e.g. @"nullable" is a real parameter
	// reference and must NOT be touched by the null conversion.
	assert.Equal(t,
		`UPDATE "t" SET "a" = $1`,
		g.PostProcess(context.Background(), `UPDATE "t" SET "a" = @"nullable"`))
}

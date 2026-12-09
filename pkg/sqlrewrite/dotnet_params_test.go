package sqlrewrite

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// MySql.Data (Connector/NET) does not use server-side prepared statements:
// NPoco builds `SET col=@0` style named parameters and the driver leaves
// them in the SQL text (observed: `syntax error at or near "=@"` from
// NPoco Database.Update). The rewriter must renumber both positional
// (@0, @1, ...) and named (@new) forms to PG $n placeholders — in first
// appearance order across the whole statement.

func TestPostProcess_DotNetParams(t *testing.T) {
	g := NewPGGenerator()

	testCases := []struct {
		name string
		in   string
		want string
	}{
		{
			"npoco update positional (Login failure shape)",
			`UPDATE merchants SET login_name=@0, login_pwd=@1, last_login_time=@2 WHERE id=@3`,
			`UPDATE merchants SET login_name=$1, login_pwd=$2, last_login_time=$3 WHERE id=$4`,
		},
		{
			"npoco named parameters",
			`UPDATE t SET a=@new, b=@old WHERE id=@new`,
			`UPDATE t SET a=$1, b=$2 WHERE id=$1`,
		},
		{
			"insert positional",
			`INSERT INTO t (a,b,c) VALUES (@0,@1,@2)`,
			`INSERT INTO t (a,b,c) VALUES ($1,$2,$3)`,
		},
		{
			"select where positional",
			`SELECT * FROM t WHERE name=@0 AND age>@1`,
			`SELECT * FROM t WHERE name=$1 AND age>$2`,
		},
		{
			"email at-sign inside string untouched",
			`SELECT * FROM t WHERE email='user@0domain.com'`,
			`SELECT * FROM t WHERE email='user@0domain.com'`,
		},
		{
			"at-sign in quoted identifier untouched",
			`SELECT "user@domain" FROM t`,
			`SELECT "user@domain" FROM t`,
		},
		{
			"user variable mention untouched",
			`SELECT '@x' FROM t`,
			`SELECT '@x' FROM t`,
		},
		{
			"double-digit parameter indices",
			`INSERT INTO t VALUES (@0,@1,@2,@3,@4,@5,@6,@7,@8,@9,@10)`,
			`INSERT INTO t VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11)`,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, g.PostProcess(tc.in))
		})
	}
}

// PostProcess runs BEFORE the rewriter's ? → $n pass, so a question mark
// must still be present here; only the @n renumbering is PostProcess's job.
// The two placeholder families are numbered independently.
func TestPostProcess_DotNetParamsAfterQuestionMarks(t *testing.T) {
	g := NewPGGenerator()

	in := `INSERT INTO t (a,b) VALUES (?, @0)`
	want := `INSERT INTO t (a,b) VALUES (?, $1)`
	assert.Equal(t, want, g.PostProcess(in))
}

// The full AST pipeline surfaces .NET parameters in the quoted user-variable
// form the TiDB parser restores (SET x=@0 → x=@"0") — the raw-text form
// never survives RestoreSQL. The rewriter must renumber that form. Note the
// restored statement quotes identifiers, so assert on the $n bindings with
// the column quotes included ("login_name"=$1), not bare login_name=$1.
func TestRewrite_DotNetUpdate(t *testing.T) {
	r := NewRewriter(true)

	// Raw .NET text in, quoted-restore form handled internally.
	pgSQL, err := r.Rewrite("UPDATE merchants SET login_name=@0 WHERE id=@1")
	require.NoError(t, err)
	assert.NotContains(t, pgSQL, "=@")
	assert.NotContains(t, pgSQL, `@"`)
	assert.Contains(t, pgSQL, `"login_name"=$1`)
	assert.Contains(t, pgSQL, `"id"=$2`)
}

// PostProcess fed the post-AST quoted form directly (what a full-pipeline
// statement looks like when it reaches this stage).
func TestPostProcess_DotNetQuotedForm(t *testing.T) {
	g := NewPGGenerator()

	in := `UPDATE "merchants" SET "login_name"=@"0" WHERE "id"=@"1"`
	want := `UPDATE "merchants" SET "login_name"=$1 WHERE "id"=$2`
	assert.Equal(t, want, g.PostProcess(in))

	// Named parameter in quoted form, reused.
	in2 := `UPDATE "t" SET "a"=@"new" WHERE "id"=@"new"`
	want2 := `UPDATE "t" SET "a"=$1 WHERE "id"=$1`
	assert.Equal(t, want2, g.PostProcess(in2))
}

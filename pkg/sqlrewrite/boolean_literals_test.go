package sqlrewrite

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
)

// MySQL semantics: TRUE and FALSE are aliases for the integer literals 1
// and 0 (no boolean type). Migrated tinyint columns become smallint, so
// `WHERE active=true` must reach PostgreSQL as `WHERE "active"=1` — the
// bare `true` keyword is a PostgreSQL boolean and dies with
// `operator does not exist: smallint = boolean` (observed with Azkaban's
// fetchAllActiveProjects).

func TestPostProcess_BooleanLiterals(t *testing.T) {
	g := NewPGGenerator()

	testCases := []struct {
		name string
		in   string
		want string
	}{
		{
			"where equals true",
			`SELECT * FROM "projects" WHERE "active"=true`,
			`SELECT * FROM "projects" WHERE "active"=1`,
		},
		{
			"where equals false with spaces",
			`SELECT * FROM t WHERE active = FALSE`,
			`SELECT * FROM t WHERE active = 0`,
		},
		{
			"mixed case true",
			`SELECT * FROM t WHERE flag=TrUe`,
			`SELECT * FROM t WHERE flag=1`,
		},
		{
			"insert values",
			`INSERT INTO t (active, deleted) VALUES (true, false)`,
			`INSERT INTO t (active, deleted) VALUES (1, 0)`,
		},
		{
			"update set",
			`UPDATE t SET active=false WHERE id=1`,
			`UPDATE t SET active=0 WHERE id=1`,
		},
		{
			"string literal value untouched",
			`SELECT * FROM t WHERE name='true'`,
			`SELECT * FROM t WHERE name='true'`,
		},
		{
			"true inside escaped-quote string untouched",
			`SELECT * FROM t WHERE note='it''s true here'`,
			`SELECT * FROM t WHERE note='it''s true here'`,
		},
		{
			"double-quoted identifier untouched",
			`SELECT "true_flag" FROM t WHERE "false"=1`,
			`SELECT "true_flag" FROM t WHERE "false"=1`,
		},
		{
			"identifier containing true as substring untouched",
			`SELECT is_true FROM t WHERE struecture=1`,
			`SELECT is_true FROM t WHERE struecture=1`,
		},
		{
			"case when true",
			`SELECT CASE WHEN true THEN 1 ELSE 0 END`,
			`SELECT CASE WHEN 1 THEN 1 ELSE 0 END`,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, g.PostProcess(context.Background(), tc.in))
		})
	}
}

func TestPostProcess_BooleanLiteralsNotInJoin(t *testing.T) {
	g := NewPGGenerator()

	// Real Azkaban query shape: the JOIN already went through the AST
	// pipeline (backticks converted, identifiers quoted).
	in := `SELECT "prj"."id" FROM "projects" "prj" JOIN "project_permissions" "prm" ON "prj"."id"="prm"."project_id" WHERE "prj"."active"=true`
	want := `SELECT "prj"."id" FROM "projects" "prj" JOIN "project_permissions" "prm" ON "prj"."id"="prm"."project_id" WHERE "prj"."active"=1`
	assert.Equal(t, want, g.PostProcess(context.Background(), in))
}

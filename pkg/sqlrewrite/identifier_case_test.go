package sqlrewrite

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// MySQL identifier lookups are case-insensitive; PostgreSQL matches QUOTED
// identifiers case-sensitively, and the migrated schema PRESERVES camelCase
// ("CreateTime", "Status" stored with case). The only casing that always
// matches every client spelling (A.STATUS, b.`Status`, ...CreateTime) is
// the catalog's own — so the rewriter maps quoted identifiers to the
// stored casing via an IdentifierResolver (NewRewriterWithResolver).
// Without a resolver (unit tests, no-pool deployments) identifiers pass
// through unchanged.

func TestRewrite_IdentifierCaseResolution(t *testing.T) {
	// Catalog stores: merchants_info(status, "CreateTime", AppName), t(Status)
	resolver := func(lowercased string) (string, bool) {
		m := map[string]string{
			"status":        "Status",
			"createtime":    "CreateTime",
			"appname":       "AppName",
			"merchants_info": "merchants_info",
			"t":             "t",
		}
		v, ok := m[lowercased]
		return v, ok
	}
	r := NewRewriterWithResolver(true, resolver)

	testCases := []struct {
		name string
		in   string
		want string
	}{
		{
			// A and ID are unknown to the catalog (alias, missing column):
			// kept as written; STATUS maps to the stored "Status".
			"uppercase client spelling maps to stored camelCase; unknowns kept",
			"SELECT A.STATUS FROM merchants_info A WHERE A.ID = 1",
			`SELECT "A"."Status" FROM "merchants_info" AS "A" WHERE "A"."ID"=1`,
		},
		{
			"client-exact camelCase stays exact",
			"SELECT merchants_info.CreateTime FROM merchants_info",
			`SELECT "merchants_info"."CreateTime" FROM "merchants_info"`,
		},
		{
			"lowercase client spelling maps up to stored case",
			"SELECT appname FROM merchants_info WHERE status = 1",
			`SELECT "AppName" FROM "merchants_info" WHERE "Status"=1`,
		},
		{
			"backtick-quoted mixed case resolves via catalog",
			"SELECT b.`Status` FROM t b",
			`SELECT "b"."Status" FROM "t" AS "b"`,
		},
		{
			"unknown identifier kept as written",
			"SELECT NoSuchColumn FROM merchants_info",
			`SELECT "NoSuchColumn" FROM "merchants_info"`,
		},
		{
			"string literal contents untouched",
			"SELECT 'Keep THIS Case' FROM merchants_info",
			`SELECT 'Keep THIS Case' FROM "merchants_info"`,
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

// Without a resolver, identifiers keep the client's casing verbatim
// (backwards-compatible behavior for no-pool deployments and unit tests).
func TestRewrite_IdentifierCaseNoResolver(t *testing.T) {
	r := NewRewriter(true)

	pgSQL, err := r.Rewrite("SELECT A.STATUS FROM merchants_info A")
	require.NoError(t, err)
	assert.Contains(t, pgSQL, `"A"."STATUS"`)
}

package sqlrewrite

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// MySQL identifier lookups are case-insensitive; PostgreSQL matches QUOTED
// identifiers case-sensitively, and the migrated schema PRESERVES camelCase
// ("CreateTime", "Status" stored with case) in td_merchant/td_conf while
// nacos stores lowercase names. The only casing that always matches every
// client spelling (A.STATUS, b.`Status`, ...CreateTime) is the target
// database catalog's own — so the rewriter maps quoted identifiers to the
// stored casing via an IdentifierResolver (NewRewriterWithResolver),
// consulted with the database carried in the rewrite context.

func TestRewrite_IdentifierCaseResolution(t *testing.T) {
	// Catalog for td_merchant: merchants_info(status, "CreateTime", AppName), t(Status)
	resolver := func(database, lowercased string) (string, bool) {
		if database != "td_merchant" {
			return "", false
		}
		m := map[string]string{
			"status":         "Status",
			"createtime":     "CreateTime",
			"appname":        "AppName",
			"merchants_info": "merchants_info",
			"t":              "t",
		}
		v, ok := m[lowercased]
		return v, ok
	}
	r := NewRewriterWithResolver(true, resolver)

	ctx := WithDatabase(context.Background(), "td_merchant")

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
			pgSQL, err := r.Rewrite(ctx, tc.in)
			require.NoError(t, err)
			assert.Equal(t, tc.want, pgSQL)
		})
	}
}

// A different database in the context consults a different catalog: the
// same resolver mapping "id" for nacos but not td_merchant is the exact
// production situation (nacos DDL is lowercase, td_* store "Id").
func TestRewrite_IdentifierCasePerDatabase(t *testing.T) {
	resolver := func(database, lowercased string) (string, bool) {
		if database == "nacos" && lowercased == "id" {
			return "id", true
		}
		if database == "td_conf" && lowercased == "id" {
			return "Id", true
		}
		return "", false
	}
	r := NewRewriterWithResolver(true, resolver)

	pgSQL, err := r.Rewrite(WithDatabase(context.Background(), "nacos"), "SELECT id FROM t")
	require.NoError(t, err)
	assert.Equal(t, `SELECT "id" FROM "t"`, pgSQL)

	pgSQL, err = r.Rewrite(WithDatabase(context.Background(), "td_conf"), "SELECT id FROM t")
	require.NoError(t, err)
	assert.Equal(t, `SELECT "Id" FROM "t"`, pgSQL)

	// No database annotation (empty ctx): resolver receives "" and keeps
	// the client's casing.
	pgSQL, err = r.Rewrite(context.Background(), "SELECT id FROM t")
	require.NoError(t, err)
	assert.Equal(t, `SELECT "id" FROM "t"`, pgSQL)
}

// Without a resolver, identifiers keep the client's casing verbatim
// (backwards-compatible behavior for no-pool deployments and unit tests).
func TestRewrite_IdentifierCaseNoResolver(t *testing.T) {
	r := NewRewriter(true)

	pgSQL, err := r.Rewrite(context.Background(), "SELECT A.STATUS FROM merchants_info A")
	require.NoError(t, err)
	assert.Contains(t, pgSQL, `"A"."STATUS"`)
}

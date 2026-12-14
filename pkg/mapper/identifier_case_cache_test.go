package mapper

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeCatalog implements CatalogQuerier with canned rows; calls counts
// query attempts (each opens a real connection in production — the count
// is how the tests catch retry storms).
type fakeCatalog struct {
	rows  [][2]string
	err   error
	calls int
}

func (f *fakeCatalog) QueryCatalog(ctx context.Context, database, sql string, onRow func(table, column string) error) error {
	f.calls++
	if f.err != nil {
		return f.err
	}
	for _, r := range f.rows {
		if err := onRow(r[0], r[1]); err != nil {
			return err
		}
	}
	return nil
}

// Production root cause (2026-12-14): the catalog row contract once let
// the callback scan pgx rows without iterating them, so every load failed
// with "number of field descriptions must equal number of values, got 2
// and 0" — the resolver became a silent no-op and td_conf/td_merchant
// queries died with `column "id" does not exist`. These tests pin the
// per-row contract, the per-database isolation, ambiguity handling, and
// the failed-load cooldown (no per-identifier connection storms).

func TestIdentifierCaseCacheResolves(t *testing.T) {
	src := &fakeCatalog{rows: [][2]string{
		{"merchants_user", "Id"},
		{"merchants_user", "CreateTime"},
		{"merchants_info", "AppName"},
	}}
	c := NewIdentifierCaseCache(src, "td_merchant")
	c.SetOnRefresh(func(db string, err error) { require.NoError(t, err) })

	r := c.Resolver()

	// Known identifiers map to stored casing, from any client spelling.
	exact, ok := r("td_merchant", "id")
	assert.True(t, ok)
	assert.Equal(t, "Id", exact)

	exact, ok = r("td_merchant", "createtime")
	assert.True(t, ok)
	assert.Equal(t, "CreateTime", exact)

	exact, ok = r("td_merchant", "appname")
	assert.True(t, ok)
	assert.Equal(t, "AppName", exact)

	// Table names resolve too.
	exact, ok = r("td_merchant", "merchants_user")
	assert.True(t, ok)
	assert.Equal(t, "merchants_user", exact)

	// Unknown identifiers miss.
	_, ok = r("td_merchant", "no_such_column")
	assert.False(t, ok)

	// Empty database falls back to the configured default.
	exact, ok = r("", "id")
	assert.True(t, ok)
	assert.Equal(t, "Id", exact)

	assert.Equal(t, 1, src.calls, "one load serves all lookups until the TTL")
}

func TestIdentifierCaseCachePerDatabase(t *testing.T) {
	src := &fakeCatalog{rows: [][2]string{{"users", "Id"}}}
	c := NewIdentifierCaseCache(src, "td_merchant")
	r := c.Resolver()

	exact, ok := r("td_conf", "id")
	assert.True(t, ok)
	assert.Equal(t, "Id", exact)
	// td_conf loaded from its own catalog (the same fake); the default
	// database resolves through the same canned rows.
	_, ok = r("", "id")
	assert.True(t, ok)
	assert.Equal(t, 2, src.calls, "databases load independently")
}

func TestIdentifierCaseCacheAmbiguousName(t *testing.T) {
	// "id" stored as Id in one table and ID in another: rewriting would
	// fix one table and break the other — must stay unresolved.
	src := &fakeCatalog{rows: [][2]string{
		{"a", "Id"},
		{"b", "ID"},
	}}
	c := NewIdentifierCaseCache(src, "db")
	r := c.Resolver()

	_, ok := r("db", "id")
	assert.False(t, ok)

	// Unambiguous names from the same catalog still resolve.
	exact, ok := r("db", "a")
	assert.True(t, ok)
	assert.Equal(t, "a", exact)
}

func TestIdentifierCaseCacheCooldownOnFailure(t *testing.T) {
	src := &fakeCatalog{err: errors.New("connection refused")}
	c := NewIdentifierCaseCache(src, "db")
	var loggedErr error
	c.SetOnRefresh(func(db string, err error) { loggedErr = err })

	r := c.Resolver()

	_, ok := r("db", "id")
	assert.False(t, ok)
	require.Error(t, loggedErr)
	assert.Equal(t, 1, src.calls)

	// Immediate second lookup: suppressed by the cooldown (a failing
	// refresh opens a fresh PG connection per attempt in production).
	_, ok = r("db", "id")
	assert.False(t, ok)
	assert.Equal(t, 1, src.calls, "failed load must not retry per lookup")
}

func TestIdentifierCaseCacheInvalidateReloads(t *testing.T) {
	src := &fakeCatalog{rows: [][2]string{{"t", "Id"}}}
	c := NewIdentifierCaseCache(src, "db")
	r := c.Resolver()

	_, ok := r("db", "id")
	assert.True(t, ok)
	assert.Equal(t, 1, src.calls)

	c.Invalidate()

	_, ok = r("db", "id")
	assert.True(t, ok)
	assert.Equal(t, 2, src.calls, "Invalidate forces a reload on next lookup")
}

func TestIdentifierCaseCacheStats(t *testing.T) {
	src := &fakeCatalog{rows: [][2]string{{"t", "Id"}, {"t2", "C2"}}}
	c := NewIdentifierCaseCache(src, "db")
	r := c.Resolver()
	_, ok := r("db", "id")
	require.True(t, ok) // forces the load

	dbs, total := c.Stats()
	assert.Equal(t, 1, dbs)
	assert.Equal(t, 4, total) // 2 tables + 2 columns
}

var _ CatalogQuerier = (*fakeCatalog)(nil)

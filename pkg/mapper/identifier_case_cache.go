package mapper

import (
	"context"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
)

// CatalogQuerier provides one-shot catalog access to a PG database: run
// a query, get rows, close. *pool.Pool implements it via
// ConnectTemporary; tests use fakes. The resolver needs nothing else.
type CatalogQuerier interface {
	// QueryCatalog runs a query on the given database ("" = the
	// configured default) and calls fn per row; fn returning an error
	// aborts. The connection is released afterwards.
	QueryCatalog(ctx context.Context, database, sql string, fn func(rows pgx.Rows) error) error
}

// IdentifierCaseCache caches, per PG database, the mapping from a
// lowercased identifier (table or column name) to the exact stored
// casing. The migration preserves camelCase quoted names ("CreateTime",
// "Status") while PostgreSQL matches quoted identifiers case-sensitively
// and MySQL clients freely mix casing (A.STATUS, b.`Status`) — the only
// casing that always matches is the catalog's own.
//
// Resolver contract (sqlrewrite.IdentifierResolver): lookup by lowercased
// name; ok=false for unknown or cross-table-ambiguous names, and the
// rewriter keeps the client's casing verbatim.
type IdentifierCaseCache struct {
	mu        sync.RWMutex
	byDB      map[string]map[string]string // database -> lowername -> exact
	loads     map[string]time.Time
	ttl       time.Duration
	src       CatalogQuerier
	defaultDB string // database name the pool serves by default
	onRefresh func(db string, err error)
}

// NewIdentifierCaseCache creates a cache over the given catalog source
// with a 5-minute TTL (matching the schema cache cadence). defaultDB names
// the pool's configured database (used as the load target and cache key).
func NewIdentifierCaseCache(src CatalogQuerier, defaultDB string) *IdentifierCaseCache {
	return &IdentifierCaseCache{
		byDB:      make(map[string]map[string]string),
		loads:     make(map[string]time.Time),
		ttl:       5 * time.Minute,
		src:       src,
		defaultDB: defaultDB,
	}
}

// Resolver returns the identifier-case lookup used by the SQL rewriter.
// database comes from the rewrite context (the session's current PG
// database); an empty database falls back to the configured default.
// Catalogs are loaded and cached per database.
func (c *IdentifierCaseCache) Resolver() func(database, lowercased string) (string, bool) {
	return func(database, lowercased string) (string, bool) {
		return c.lookup(database, lowercased)
	}
}

func (c *IdentifierCaseCache) lookup(database, lowercased string) (string, bool) {
	if database == "" {
		database = c.dbKey()
	}

	c.mu.RLock()
	m, ok := c.byDB[database]
	fresh := ok && time.Since(c.loads[database]) < c.ttl
	c.mu.RUnlock()
	if !fresh {
		c.refresh(database)
		c.mu.RLock()
		m = c.byDB[database]
		c.mu.RUnlock()
	}
	if m == nil {
		return "", false
	}
	exact, ok := m[lowercased]
	return exact, ok
}

// dbKey returns the database key used for caching.
func (c *IdentifierCaseCache) dbKey() string {
	if c.defaultDB != "" {
		return c.defaultDB
	}
	return "_default_"
}

// Invalidate drops the cached map for every database, so the next lookup
// reloads the catalog. Called on DDL (CREATE/ALTER/DROP TABLE): newly
// created or renamed columns must be visible to the resolver immediately,
// not after the TTL (observed: Save creating user rows failed with
// `column "id" does not exist` against tables created after the cache
// was loaded).
func (c *IdentifierCaseCache) Invalidate() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.byDB = make(map[string]map[string]string)
	c.loads = make(map[string]time.Time)
}

// refresh reloads the identifier-casing map for one database. On any
// failure the previous map stays (stale beats empty) and the next lookup
// retries after the TTL. Load results are observable via Stats; the
// onRefresh hook (optional) lets the process log load failures — a
// silent empty cache turns the resolver into a no-op and client casing
// flows through untouched (observed: Save failing with
// `column "id" does not exist` with no error anywhere).
func (c *IdentifierCaseCache) refresh(db string) {
	m := make(map[string]string)
	err := c.src.QueryCatalog(context.Background(), db, `
		SELECT c.relname, a.attname
		FROM pg_catalog.pg_attribute a
		JOIN pg_catalog.pg_class c ON a.attrelid = c.oid
		JOIN pg_catalog.pg_namespace n ON c.relnamespace = n.oid
		WHERE a.attnum > 0
		  AND NOT a.attisdropped
		  AND c.relkind IN ('r', 'v', 'm', 'p')
		  AND n.nspname NOT IN ('pg_catalog', 'information_schema', 'pg_toast')
	`, func(rows pgx.Rows) error {
		var table, column string
		if err := rows.Scan(&table, &column); err != nil {
			return err
		}
		add := func(name string) {
			if name == "" {
				return
			}
			low := lowerASCII(name)
			if prev, exists := m[low]; exists && prev != name {
				// Same lowercase name stored with different casings in
				// different tables: ambiguous, rewriting would fix one
				// table and break another — leave unresolved.
				delete(m, low)
				return
			}
			m[low] = name
		}
		add(table)
		add(column)
		return nil
	})
	if err != nil {
		if c.onRefresh != nil {
			c.onRefresh(db, err)
		}
		return
	}

	c.mu.Lock()
	c.byDB[db] = m
	c.loads[db] = time.Now()
	c.mu.Unlock()
	if c.onRefresh != nil {
		c.onRefresh(db, nil)
	}
}

// SetOnRefresh installs a load-observer (typically a logger callback).
func (c *IdentifierCaseCache) SetOnRefresh(fn func(db string, err error)) {
	c.onRefresh = fn
}

// Stats reports (databases loaded, total identifiers) for observability.
func (c *IdentifierCaseCache) Stats() (int, int) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	total := 0
	for _, m := range c.byDB {
		total += len(m)
	}
	return len(c.byDB), total
}

func lowerASCII(s string) string {
	b := []byte(s)
	for i := range b {
		if b[i] >= 'A' && b[i] <= 'Z' {
			b[i] += 32
		}
	}
	return string(b)
}

package mapper

import (
	"context"
	"sync"
	"time"
)

// CatalogQuerier provides one-shot catalog access to a PG database:
// execute the query and invoke onRow for each result row with its two
// string columns (table name, column name). *pool.Pool implements it via
// a dedicated extended-protocol connection; tests use fakes.
//
// The per-row contract is deliberate: an earlier design handed the raw
// pgx.Rows to the caller, whose callback scanned without ever calling
// Next — every load failed with pgx's "number of field descriptions must
// equal number of values, got 2 and 0" (values are empty until Next), the
// resolver silently degraded to a no-op, and each failed lookup opened a
// fresh PG connection (retry storm). Row iteration lives here now.
type CatalogQuerier interface {
	QueryCatalog(ctx context.Context, database, sql string, onRow func(table, column string) error) error
}

// IdentifierCaseCache caches, per PG database, the mapping from a
// lowercased identifier (table or column name) to the exact stored
// casing. The migration preserves camelCase quoted names ("CreateTime",
// "Status") in td_merchant/td_conf while nacos stores lowercase names
// and PostgreSQL matches quoted identifiers case-sensitively — the only
// casing that always matches every client spelling is the catalog's own.
type IdentifierCaseCache struct {
	mu        sync.RWMutex
	byDB      map[string]map[string]string // database -> lowername -> exact
	loads     map[string]time.Time         // database -> last successful load
	failures  map[string]time.Time         // database -> last failed load
	ttl       time.Duration
	cooldown  time.Duration // failed-load retry suppression window
	src       CatalogQuerier
	defaultDB string
	onRefresh func(db string, err error)
}

// NewIdentifierCaseCache creates a cache over the given catalog source.
// defaultDB names the pool's configured database (the lookup fallback for
// sessions without a database annotation). TTL 5 minutes matches the
// schema cache cadence; failed loads retry no more than once per cooldown
// window (each retry opens a dedicated connection — a failing source must
// not turn into a per-query connection storm).
func NewIdentifierCaseCache(src CatalogQuerier, defaultDB string) *IdentifierCaseCache {
	return &IdentifierCaseCache{
		byDB:      make(map[string]map[string]string),
		loads:     make(map[string]time.Time),
		failures:  make(map[string]time.Time),
		ttl:       5 * time.Minute,
		cooldown:  30 * time.Second,
		src:       src,
		defaultDB: defaultDB,
	}
}

// SetOnRefresh installs a load observer (typically a logger callback);
// err == nil marks a successful load.
func (c *IdentifierCaseCache) SetOnRefresh(fn func(db string, err error)) {
	c.onRefresh = fn
}

// Resolver returns the identifier-case lookup used by the SQL rewriter.
// database comes from the rewrite context (the session's current PG
// database); empty falls back to the configured default.
func (c *IdentifierCaseCache) Resolver() func(database, lowercased string) (string, bool) {
	return func(database, lowercased string) (string, bool) {
		return c.lookup(database, lowercased)
	}
}

func (c *IdentifierCaseCache) lookup(database, lowercased string) (string, bool) {
	if database == "" {
		database = c.defaultDB
	}

	c.mu.RLock()
	m, loaded := c.byDB[database]
	fresh := loaded && time.Since(c.loads[database]) < c.ttl
	cooling := !loaded && time.Since(c.failures[database]) < c.cooldown
	c.mu.RUnlock()
	if fresh {
		exact, ok := m[lowercased]
		return exact, ok
	}
	if cooling {
		return "", false // recent load failure: no map, no retry storm
	}

	c.refresh(database)

	c.mu.RLock()
	m = c.byDB[database]
	c.mu.RUnlock()
	if m == nil {
		return "", false
	}
	exact, ok := m[lowercased]
	return exact, ok
}

// Invalidate drops every cached map, so the next lookup reloads. Called on
// DDL (CREATE/ALTER/DROP TABLE): newly created or renamed columns must
// be visible to the resolver immediately, not after the TTL.
func (c *IdentifierCaseCache) Invalidate() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.byDB = make(map[string]map[string]string)
	c.loads = make(map[string]time.Time)
	c.failures = make(map[string]time.Time)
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

func (c *IdentifierCaseCache) dbKey() string {
	if c.defaultDB != "" {
		return c.defaultDB
	}
	return "_default_"
}

// refresh reloads the identifier-casing map for one database. On failure
// the failure timestamp is recorded (suppressing retries for one cooldown
// window) and the previous map, if any, stays. The onRefresh hook makes
// both outcomes observable — a silently empty cache turns the resolver
// into a no-op while client casing flows through untouched (observed:
// TD.Config inserts and TD.Merchants Save failing with
// `column "id" does not exist`, with no error anywhere).
func (c *IdentifierCaseCache) refresh(db string) {
	m := make(map[string]string)
	add := func(name string) {
		if name == "" {
			return
		}
		low := lowerASCII(name)
		if prev, exists := m[low]; exists && prev != name {
			// Same lowercase name stored with different casings across
			// tables: ambiguous — rewriting would fix one table and break
			// another, so leave it unresolved (client casing kept).
			delete(m, low)
			return
		}
		m[low] = name
	}

	err := c.src.QueryCatalog(context.Background(), db, `
		SELECT c.relname, a.attname
		FROM pg_catalog.pg_attribute a
		JOIN pg_catalog.pg_class c ON a.attrelid = c.oid
		JOIN pg_catalog.pg_namespace n ON c.relnamespace = n.oid
		WHERE a.attnum > 0
		  AND NOT a.attisdropped
		  AND c.relkind IN ('r', 'v', 'm', 'p')
		  AND n.nspname NOT IN ('pg_catalog', 'information_schema', 'pg_toast')
	`, func(table, column string) error {
		add(table)
		add(column)
		return nil
	})

	c.mu.Lock()
	if err != nil {
		c.failures[db] = time.Now()
	} else {
		c.byDB[db] = m
		c.loads[db] = time.Now()
		delete(c.failures, db)
	}
	c.mu.Unlock()

	if c.onRefresh != nil {
		c.onRefresh(db, err)
	}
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

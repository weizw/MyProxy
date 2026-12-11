package mapper

import (
	"context"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// IdentifierCaseCache caches, per PG database, the mapping from a
// lowercased identifier (table, column, alias-independent) to the exact
// stored casing. The migration preserves camelCase quoted names
// ("CreateTime", "Status") while PostgreSQL matches quoted identifiers
// case-sensitively and MySQL clients freely mix casing — the only casing
// that always matches is the catalog's own.
//
// The resolver contract (sqlrewrite.IdentifierResolver): lookup by
// lowercased name, returning the exact stored name. Unknown names pass
// through unchanged (kept as the client wrote them).
type IdentifierCaseCache struct {
	mu    sync.RWMutex
	byDB  map[string]map[string]string // database -> lowername -> exact
	loads map[string]time.Time        // database -> last load time
	ttl   time.Duration
}

// NewIdentifierCaseCache creates a cache with a 5-minute TTL, matching the
// schema cache cadence.
func NewIdentifierCaseCache() *IdentifierCaseCache {
	return &IdentifierCaseCache{
		byDB:  make(map[string]map[string]string),
		loads: make(map[string]time.Time),
		ttl:   5 * time.Minute,
	}
}

// Resolver returns a lookup function bound to the pool. The database key
// comes from the pool's default database; per-session databases resolve
// through the same pool via separate cached entries keyed by current_database().
func (c *IdentifierCaseCache) Resolver(pool *pgxpool.Pool) func(string) (string, bool) {
	return func(lowercased string) (string, bool) {
		// The pool's connections may point at different databases over
		// their lifetime (AcquireForSessionInDatabase reconnects); key the
		// cache by the database each load actually queried. Use a fixed
		// key from the pool config for the first load and re-check
		// current_database() on refresh; simplest correct approach: load
		// per current_database() at load time.
		return c.lookup(pool, lowercased)
	}
}

func (c *IdentifierCaseCache) lookup(pool *pgxpool.Pool, lowercased string) (string, bool) {
	// Determine the active database cheaply: the pool config carries it.
	db := pool.Config().ConnConfig.Database

	c.mu.RLock()
	m, ok := c.byDB[db]
	fresh := ok && time.Since(c.loads[db]) < c.ttl
	c.mu.RUnlock()
	if !fresh {
		c.refresh(pool, db)
		c.mu.RLock()
		m = c.byDB[db]
		c.mu.RUnlock()
	}
	if m == nil {
		return "", false
	}
	exact, ok := m[lowercased]
	return exact, ok
}

// refresh reloads the identifier-casing map for one database. On any
// failure the previous map stays (stale beats empty) and the next lookup
// retries after the TTL.
func (c *IdentifierCaseCache) refresh(pool *pgxpool.Pool, db string) {
	conn, err := pool.Acquire(context.Background())
	if err != nil {
		return
	}
	defer conn.Release()

	// actual database of this connection (may differ from config under
	// database switching)
	var actualDB string
	if err := conn.QueryRow(context.Background(), "SELECT current_database()").Scan(&actualDB); err != nil {
		return
	}

	rows, err := conn.Query(context.Background(), `
		SELECT n.nspname, c.relname, a.attname
		FROM pg_catalog.pg_attribute a
		JOIN pg_catalog.pg_class c ON a.attrelid = c.oid
		JOIN pg_catalog.pg_namespace n ON c.relnamespace = n.oid
		WHERE a.attnum > 0
		  AND NOT a.attisdropped
		  AND c.relkind IN ('r', 'v', 'm', 'p')
		UNION ALL
		SELECT n.nspname, c.relname, ''::name
		FROM pg_catalog.pg_class c
		JOIN pg_catalog.pg_namespace n ON c.relnamespace = n.oid
		WHERE c.relkind IN ('r', 'v', 'm', 'p')
	`)
	if err != nil {
		return
	}
	defer rows.Close()

	m := make(map[string]string)
	for rows.Next() {
		var schema, table, column string
		if err := rows.Scan(&schema, &table, &column); err != nil {
			return
		}
		// Register table and column names. When the same lowercase name
		// maps to DIFFERENT stored casings across tables, the name is
		// ambiguous — remove it so the resolver keeps the client's casing
		// (rewriting it would fix one table and break another).
		add := func(name string) {
			if name == "" {
				return
			}
			low := lowerASCII(name)
			if prev, exists := m[low]; exists && prev != name {
				delete(m, low) // ambiguous across tables
				return
			}
			m[low] = name
		}
		add(table)
		add(column)
	}
	if err := rows.Err(); err != nil {
		return
	}

	c.mu.Lock()
	c.byDB[actualDB] = m
	c.loads[actualDB] = time.Now()
	c.mu.Unlock()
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

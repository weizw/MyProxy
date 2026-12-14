package sqlrewrite

import "context"

// ctxKeyDatabase is the context key carrying the PG database the session
// connection is attached to during a rewrite. The identifier-case resolver
// is per-database: nacos stores all-lowercase names, td_merchant/td_conf
// store camelCase ("Id"), so the catalog to consult depends on which
// database the statement will run against.
type ctxKeyDatabase struct{}

// WithDatabase returns a context annotated with the PG database the
// rewritten statement targets ("" clears to the default).
func WithDatabase(ctx context.Context, database string) context.Context {
	return context.WithValue(ctx, ctxKeyDatabase{}, database)
}

// DatabaseFromContext returns the target database annotation, or "".
func DatabaseFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	v, _ := ctx.Value(ctxKeyDatabase{}).(string)
	return v
}

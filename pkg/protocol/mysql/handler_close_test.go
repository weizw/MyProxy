package mysql

import (
	"testing"

	"MyProxy/pkg/observability"
	"MyProxy/pkg/session"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A session's resources must be released exactly once. COM_QUIT closes via
// HandleOtherCommand, and — after the fix — the accept loop defers Close for
// clients that vanish without COM_QUIT (crash, container kill, TCP reset).
// Both paths can fire for the same session; a double release must not
// double-decrement the connection gauge or double-release the dedicated
// PostgreSQL connection (leaked connections exhaust the server with 53300
// "too many clients", observed with Azkaban crash-restart loops).

func TestConnectionHandlerCloseIsIdempotent(t *testing.T) {
	metrics := observability.NewMetrics()
	sessionMgr := session.NewManager()
	logger, err := observability.NewLogger("info", "json", true)
	require.NoError(t, err)

	// Close touches the pool only when ch.pgConn != nil; here it is nil, so
	// a nil pool keeps the test local (pool.NewPool would dial PostgreSQL).
	h := &Handler{
		pgPool:     nil,
		sessionMgr: sessionMgr,
		metrics:    metrics,
		logger:     logger,
	}
	sess := session.NewSession("root", "nacos", "127.0.0.1:55555")
	sessionMgr.AddSession(sess)
	metrics.IncActiveConnections() // as NewConnection does

	ch := &ConnectionHandler{handler: h, session: sess}

	// COM_QUIT path fires first, the deferred accept-loop Close fires again.
	ch.Close()
	ch.Close()

	assert.Equal(t, float64(0), testutil.ToFloat64(metrics.ActiveConnections),
		"double Close must not double-decrement the active-connections gauge")

	_, ok := sessionMgr.GetSession(sess.ID)
	assert.False(t, ok, "session must be removed from the manager exactly once")
}

package sqlrewrite

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// MySQL DELETE ... LIMIT n (nacos's history-config cleaner issues
// `DELETE FROM his_config_info WHERE gmt_modified < '...' LIMIT 1000` on a
// schedule) is not valid PostgreSQL. It must be rewritten to a bounded
// delete via ctid — ctid avoids assuming any particular key column:
//
//	DELETE FROM t WHERE cond LIMIT n
//	  -> DELETE FROM t WHERE ctid IN (SELECT ctid FROM t WHERE cond LIMIT n)
//	DELETE FROM t LIMIT n
//	  -> DELETE FROM t WHERE ctid IN (SELECT ctid FROM t LIMIT n)

func TestPostProcess_DeleteLimitWithWhere(t *testing.T) {
	g := NewPGGenerator()

	in := "DELETE FROM his_config_info WHERE gmt_modified < '2026-11-07 00:39:21.0' LIMIT 1000"
	want := "DELETE FROM his_config_info WHERE ctid IN (SELECT ctid FROM his_config_info WHERE gmt_modified < '2026-11-07 00:39:21.0' LIMIT 1000)"
	assert.Equal(t, want, g.PostProcess(context.Background(), in))
}

func TestPostProcess_DeleteLimitNoWhere(t *testing.T) {
	g := NewPGGenerator()

	in := "DELETE FROM logs LIMIT 500"
	want := "DELETE FROM logs WHERE ctid IN (SELECT ctid FROM logs LIMIT 500)"
	assert.Equal(t, want, g.PostProcess(context.Background(), in))
}

func TestPostProcess_DeleteLimitQuotedIdentifiers(t *testing.T) {
	// The AST pipeline (TiDB restore + backtick replacement) hands PostProcess
	// double-quoted identifiers, possibly schema-qualified. PostProcess's
	// first step converts backticks to double quotes, so backticked input
	// comes out double-quoted (existing, correct behavior).
	g := NewPGGenerator()

	in := `DELETE FROM "his_config_info" WHERE gmt_modified < '2026-11-07 00:39:21.0' LIMIT 1000`
	want := `DELETE FROM "his_config_info" WHERE ctid IN (SELECT ctid FROM "his_config_info" WHERE gmt_modified < '2026-11-07 00:39:21.0' LIMIT 1000)`
	assert.Equal(t, want, g.PostProcess(context.Background(), in))

	in = "DELETE FROM `nacos`.`logs` LIMIT 10"
	want = `DELETE FROM "nacos"."logs" WHERE ctid IN (SELECT ctid FROM "nacos"."logs" LIMIT 10)`
	assert.Equal(t, want, g.PostProcess(context.Background(), in))
}

func TestPostProcess_DeleteLimitLowercaseAndSemicolon(t *testing.T) {
	g := NewPGGenerator()

	in := "delete from his_config_info where gmt_modified < '2026-01-01' limit 25;"
	want := "delete from his_config_info WHERE ctid IN (SELECT ctid FROM his_config_info WHERE gmt_modified < '2026-01-01' LIMIT 25)"
	assert.Equal(t, want, g.PostProcess(context.Background(), in))
}

func TestPostProcess_DeleteWithoutLimitUntouched(t *testing.T) {
	g := NewPGGenerator()

	in := "DELETE FROM his_config_info WHERE gmt_modified < '2026-11-07 00:39:21.0'"
	assert.Equal(t, in, g.PostProcess(context.Background(), in))
}

func TestPostProcess_DeleteLimitWithNestedLimitUntouched(t *testing.T) {
	// A WHERE clause containing its own LIMIT (subquery) is too risky to
	// rewrite by regex: leave it as-is.
	g := NewPGGenerator()

	in := "DELETE FROM t WHERE id IN (SELECT id FROM s LIMIT 5) LIMIT 10"
	assert.Equal(t, in, g.PostProcess(context.Background(), in))
}

func TestRewrite_DeleteLimitEndToEnd(t *testing.T) {
	// Full pipeline: TiDB parses DELETE ... LIMIT, restores it in MySQL
	// syntax; PostProcess must turn it into valid PostgreSQL.
	r := NewRewriter(true)

	sql := "DELETE FROM his_config_info WHERE gmt_modified < '2026-11-07 00:39:21.0' LIMIT 1000"
	pgSQL, err := r.Rewrite(context.Background(), sql)
	require.NoError(t, err)
	assert.Contains(t, pgSQL, "ctid IN")
	assert.Contains(t, pgSQL, "LIMIT 1000")
	// No MySQL LIMIT may remain at the top level of the DELETE.
	assert.NotRegexp(t, `(?i)^\s*DELETE\b[^;]*\bLIMIT\s+\d+\s*;?\s*$`, pgSQL)
}

func TestDetectUnsupported_NoDeleteLimitAnymore(t *testing.T) {
	// DELETE ... LIMIT is now rewritten, so the detector must no longer
	// report it as an unsupported feature (it previously logged an ERROR
	// for every nacos history-cleanup run).
	d := NewUnsupportedDetector()
	features := d.Detect("DELETE FROM his_config_info WHERE gmt_modified < '2026-11-07 00:39:21.0' LIMIT 1000")
	for _, f := range features {
		assert.NotEqual(t, "DELETE ... LIMIT", f.Feature)
	}
}

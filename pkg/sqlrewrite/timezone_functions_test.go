package sqlrewrite

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// MySql.Data (Connector/NET) opens every connection with a timezone-offset
// probe built on MySQL functions PG lacks (observed:
// `function utc_timestamp() does not exist` from Driver.GetTimeZoneOffset).
// The rewriter must translate:
//
//	UTC_TIMESTAMP()               -> (now() AT TIME ZONE 'utc')
//	TIMEDIFF(a, b)                -> ((a)::timestamp - (b)::timestamp)
//	TIMESTAMPDIFF(unit, a, b)    -> EXTRACT(EPOCH FROM (b - a)) scaled by unit
//
// Inputs below are in the post-AST-restore form (uppercase keywords, NOW
// already mapped to CURRENT_TIMESTAMP()).

func TestPostProcess_TimezoneFunctions(t *testing.T) {
	g := NewPGGenerator()

	testCases := []struct {
		name string
		in   string
		want string
	}{
		{
			"timediff with utc_timestamp (Connector/NET probe)",
			`SELECT TIMEDIFF(CURRENT_TIMESTAMP(), UTC_TIMESTAMP())`,
			`SELECT ((CURRENT_TIMESTAMP)::timestamp - ((now() AT TIME ZONE 'utc'))::timestamp)`,
		},
		{
			"bare utc_timestamp",
			`SELECT UTC_TIMESTAMP()`,
			`SELECT (now() AT TIME ZONE 'utc')`,
		},
		{
			"lowercase utc_timestamp",
			`SELECT utc_timestamp()`,
			`SELECT (now() AT TIME ZONE 'utc')`,
		},
		{
			"timestampdiff minute",
			`SELECT TIMESTAMPDIFF(MINUTE, UTC_TIMESTAMP(), CURRENT_TIMESTAMP())`,
			`SELECT (EXTRACT(EPOCH FROM ((CURRENT_TIMESTAMP)::timestamp - ((now() AT TIME ZONE 'utc'))::timestamp)) / 60)::bigint`,
		},
		{
			"timestampdiff hour",
			`SELECT TIMESTAMPDIFF(HOUR, UTC_TIMESTAMP(), CURRENT_TIMESTAMP())`,
			`SELECT (EXTRACT(EPOCH FROM ((CURRENT_TIMESTAMP)::timestamp - ((now() AT TIME ZONE 'utc'))::timestamp)) / 3600)::bigint`,
		},
		{
			"timestampdiff second",
			`SELECT TIMESTAMPDIFF(SECOND, CURRENT_TIMESTAMP(), CURRENT_TIMESTAMP())`,
			`SELECT EXTRACT(EPOCH FROM ((CURRENT_TIMESTAMP)::timestamp - (CURRENT_TIMESTAMP)::timestamp))::bigint`,
		},
		{
			"timestampdiff day",
			`SELECT TIMESTAMPDIFF(DAY, CURRENT_TIMESTAMP(), CURRENT_TIMESTAMP())`,
			`SELECT (EXTRACT(EPOCH FROM ((CURRENT_TIMESTAMP)::timestamp - (CURRENT_TIMESTAMP)::timestamp)) / 86400)::bigint`,
		},
		{
			"utc_timestamp inside string untouched",
			`SELECT 'UTC_TIMESTAMP() helper' FROM t`,
			`SELECT 'UTC_TIMESTAMP() helper' FROM t`,
		},
		{
			"timediff inside string untouched",
			`SELECT c FROM t WHERE c='TIMEDIFF(NOW(), UTC_TIMESTAMP())'`,
			`SELECT c FROM t WHERE c='TIMEDIFF(NOW(), UTC_TIMESTAMP())'`,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, g.PostProcess(context.Background(), tc.in))
		})
	}
}

func TestRewrite_TimezoneProbe(t *testing.T) {
	r := NewRewriter(true)

	pgSQL, err := r.Rewrite(context.Background(), "SELECT TIMEDIFF(NOW(), UTC_TIMESTAMP())")
	require.NoError(t, err)
	assert.NotContains(t, pgSQL, "TIMEDIFF")
	assert.NotContains(t, pgSQL, "UTC_TIMESTAMP")
	assert.Contains(t, pgSQL, "AT TIME ZONE 'utc'")
}

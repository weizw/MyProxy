package mysql

import (
	"testing"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/stretchr/testify/assert"
)

// MySql.Data's Driver.GetTimeZoneOffset runs
// `SELECT TIMEDIFF(NOW(), UTC_TIMESTAMP())` on every physical connect and
// int.Parse()es the result (e.g. "08:00:00" split on ':'). The proxy used
// to render PG intervals with fmt.Sprintf("%v", pgtype.Interval) —
// sending the struct literal "{28800000000 0 0}" to the client, which
// dies with FormatException "Input string was not in a correct format"
// (observed in TD.Merchants Login, stack truncated by `throw ex`).
// Intervals must render as MySQL TIME strings: [-]HH:MM:SS[.ffffff].

func TestFormatInterval(t *testing.T) {
	testCases := []struct {
		name string
		in   pgtype.Interval
		want string
	}{
		{
			"eight hours (CST offset, no fractional)",
			pgtype.Interval{Microseconds: 8 * 3600 * 1000000, Valid: true},
			"08:00:00",
		},
		{
			"eight hours with microseconds ignored when zero",
			pgtype.Interval{Microseconds: 8*3600*1000000 + 500000, Valid: true},
			"08:00:00.500000",
		},
		{
			"zero (UTC session)",
			pgtype.Interval{Microseconds: 0, Valid: true},
			"00:00:00",
		},
		{
			"negative offset (western timezone)",
			pgtype.Interval{Microseconds: -5 * 3600 * 1000000, Valid: true},
			"-05:00:00",
		},
		{
			"minutes and seconds",
			pgtype.Interval{Microseconds: 3725500000, Valid: true}, // 1h 2m 5.5s
			"01:02:05.500000",
		},
		{
			"days folded into hours (MySQL TIME allows >24h)",
			pgtype.Interval{Days: 1, Microseconds: 3600 * 1000000, Valid: true},
			"25:00:00",
		},
		{
			"months folded via 30-day approximation",
			pgtype.Interval{Months: 1, Microseconds: 0, Valid: true},
			"720:00:00",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, formatInterval(tc.in))
		})
	}
}

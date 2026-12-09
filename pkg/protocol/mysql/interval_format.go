package mysql

import (
	"fmt"

	"github.com/jackc/pgx/v5/pgtype"
)

// formatInterval renders a PostgreSQL interval as a MySQL TIME string
// "[-]HH:MM:SS[.ffffff]".
//
// MySQL clients parse TIMEDIFF-style results by splitting on ':' and
// int.Parse()ing the parts — MySql.Data's Driver.GetTimeZoneOffset does
// exactly that on every physical connect with
// `SELECT TIMEDIFF(NOW(), UTC_TIMESTAMP())`. The previous default-branch
// Sprintf("%v", pgtype.Interval) sent the struct literal "{28800000000 0 0}"
// and crashed such clients with FormatException.
//
// PostgreSQL interval month/day components (only produced by arithmetic on
// months/years, never by timestamp subtraction) fold into hours via the
// 30-day month approximation; the fractional part is omitted when zero to
// match MySQL's default rendering.
func formatInterval(v pgtype.Interval) string {
	if !v.Valid {
		return ""
	}

	micros := v.Microseconds +
		int64(v.Days)*24*3600*1000000 +
		int64(v.Months)*30*24*3600*1000000

	neg := micros < 0
	if neg {
		micros = -micros
	}

	hours := micros / 3600000000
	minutes := (micros % 3600000000) / 60000000
	seconds := (micros % 60000000) / 1000000
	frac := micros % 1000000

	out := fmt.Sprintf("%02d:%02d:%02d", hours, minutes, seconds)
	if frac > 0 {
		out += fmt.Sprintf(".%06d", frac)
	}
	if neg {
		out = "-" + out
	}
	return out
}

package mapper

import "strings"

// StripLeadingComments removes leading /* ... */ comments and surrounding
// whitespace from a SQL statement.
//
// Connector/J prefixes every query with a "/* mysql-connector-java ... */"
// comment. Statement-type dispatch throughout the proxy is prefix-based
// (IsShowStatement, IsSetStatement, and the SHOW emulator's branches), so an
// unstripped comment makes SHOW/SET/USE fall through to the rewriter and
// reach PostgreSQL as-is, where it surfaces as confusing syntax errors
// (observed live: `syntax error at or near "VARIABLES"`). Comments inside
// or trailing the statement are left untouched; an unterminated leading
// comment is returned intact rather than truncating the query.
func StripLeadingComments(sql string) string {
	for {
		s := strings.TrimSpace(sql)
		if !strings.HasPrefix(s, "/*") {
			return s
		}
		end := strings.Index(s, "*/")
		if end < 0 {
			return s
		}
		sql = s[end+len("*/"):]
	}
}

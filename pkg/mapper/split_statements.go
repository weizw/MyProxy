package mapper

import "strings"

// SplitStatements splits a possibly multi-statement COM_QUERY payload into
// individual statements, honoring string literals ('...' with \-escapes
// and '' doubling) so semicolons inside data never split.
//
// MySql.Data sends NPoco's Insert suffix as one packet:
// `INSERT ...;\nSELECT @@IDENTITY AS NewID` — the rewrite pipeline executes
// only the first parsed statement, so the entry point must split, execute
// all, and return the last result (ExecuteScalar reads it; a dropped
// suffix surfaced as null and crashed long.Parse in TD.Config).
func SplitStatements(sql string) []string {
	// Fast path: no semicolon outside strings → single statement.
	if !strings.Contains(sql, ";") {
		if strings.TrimSpace(sql) == "" {
			return nil
		}
		return []string{sql}
	}

	var out []string
	n := len(sql)
	start := 0
	i := 0
	for i < n {
		switch sql[i] {
		case '\'':
			// Skip a full string literal with MySQL escaping rules.
			end := i + 1
			for end < n {
				if sql[end] == '\\' && end+1 < n {
					end += 2
					continue
				}
				if sql[end] == '\'' {
					if end+1 < n && sql[end+1] == '\'' {
						end += 2
						continue
					}
					end++
					break
				}
				end++
			}
			i = end
		case ';':
			stmt := strings.TrimSpace(sql[start:i])
			if stmt != "" {
				out = append(out, stmt)
			}
			i++
			start = i
		default:
			i++
		}
	}
	tail := strings.TrimSpace(sql[start:])
	if tail != "" {
		out = append(out, tail)
	}
	return out
}

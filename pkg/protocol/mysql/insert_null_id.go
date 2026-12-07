package mysql

import (
	"regexp"
	"strings"
)

// insertColumnsPattern captures the column list and VALUES part of a
// rewritten prepared INSERT:
//
//	INSERT INTO <table> (<cols>) VALUES (<placeholders>)
//
// Identifiers may be bare, "double-quoted", or schema-qualified.
var insertColumnsPattern = regexp.MustCompile(`(?is)^(\s*INSERT\s+(?:IGNORE\s+)?INTO\s+(?:[A-Za-z0-9_$"]+(?:\s*\.\s*[A-Za-z0-9_$"]+)*\s+)?\()([^)]+)(\)\s*VALUES\s*\()([^)]+)(\).*)$`)

// StripAutoIncrementNullParam implements MySQL's AUTO_INCREMENT semantics for
// prepared INSERTs: a NULL parameter bound to the table's auto-increment
// column means "generate the value", but PostgreSQL takes the explicit NULL
// literally and fails with 23502 (bypassing the column's nextval() default).
//
// When the column list contains autoIncrCol and the corresponding bound
// argument is nil, the (column, placeholder) pair is dropped and the $n
// placeholders renumbered. Non-NULL values are kept (explicit ids pass
// through). Statements without a column list, non-INSERT statements, or
// mismatched placeholder/argument counts are returned unchanged.
//
// autoIncrCol must be non-empty; empty means "no auto-increment column",
// a no-op.
func StripAutoIncrementNullParam(sql string, args []interface{}, autoIncrCol string) (string, []interface{}, bool) {
	if autoIncrCol == "" || len(args) == 0 {
		return sql, args, false
	}

	m := insertColumnsPattern.FindStringSubmatch(sql)
	if m == nil {
		return sql, args, false
	}

	colsPart, valuesPart := m[2], m[4]
	colFields := splitTopLevel(colsPart)
	valFields := splitTopLevel(valuesPart)
	if len(colFields) != len(valFields) || len(colFields) != len(args) {
		return sql, args, false
	}

	// Locate the auto-increment column's index.
	targetIdx := -1
	for i, col := range colFields {
		if stripIdentQuotes(strings.TrimSpace(col)) == strings.ToLower(autoIncrCol) {
			targetIdx = i
			break
		}
	}
	if targetIdx == -1 || args[targetIdx] != nil {
		return sql, args, false
	}

	// Rebuild without the target column; renumber $n placeholders.
	newCols := make([]string, 0, len(colFields)-1)
	newVals := make([]string, 0, len(valFields)-1)
	newArgs := make([]interface{}, 0, len(args)-1)
	n := 0
	for i, col := range colFields {
		if i == targetIdx {
			continue
		}
		newCols = append(newCols, strings.TrimSpace(col))
		newVals = append(newVals, "$"+itoa(n+1))
		newArgs = append(newArgs, args[i])
		n++
	}

	// m[1] ends with "(", m[3] is ") VALUES (", m[5] starts with ")" and
	// carries the rest of the statement — reuse the captured groups instead
	// of writing our own parens.
	var b strings.Builder
	b.WriteString(m[1])
	b.WriteString(strings.Join(newCols, ", "))
	b.WriteString(m[3])
	b.WriteString(strings.Join(newVals, ", "))
	b.WriteString(m[5])
	return b.String(), newArgs, true
}

// splitTopLevel splits a comma list, ignoring commas inside parentheses
// (e.g. array literals, function calls).
func splitTopLevel(s string) []string {
	var out []string
	depth := 0
	start := 0
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '(':
			depth++
		case ')':
			depth--
		case ',':
			if depth == 0 {
				out = append(out, s[start:i])
				start = i + 1
			}
		}
	}
	out = append(out, s[start:])
	return out
}

// stripIdentQuotes removes double-quote/backtick pairs and lower-cases.
func stripIdentQuotes(s string) string {
	s = strings.TrimSpace(s)
	s = strings.ReplaceAll(s, `"`, "")
	s = strings.ReplaceAll(s, "`", "")
	return strings.ToLower(s)
}

func itoa(n int) string {
	if n < 10 {
		return string(rune('0' + n))
	}
	return itoa(n/10) + string(rune('0'+n%10))
}

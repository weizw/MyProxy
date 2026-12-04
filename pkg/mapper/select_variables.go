package mapper

import (
	"regexp"
	"strings"
)

// SelectVariableItem is one @@variable reference in a
// SELECT @@a AS x, @@b AS y, ... statement.
type SelectVariableItem struct {
	Name     string // variable name, scope prefix stripped, lower-cased
	Alias    string // column alias ("" when the client gave none)
	IsGlobal bool
}

var selectVarLeadingComment = regexp.MustCompile(`(?s)\A\s*/\*.*?\*/`)

var selectVarNamePattern = regexp.MustCompile(`^[a-zA-Z0-9_]+$`)

// ParseSelectVariableList parses connector handshake queries of the form
//
//	[/* comment */]SELECT @@[scope.]name [AS alias], @@[scope.]name [AS alias], ...
//
// where scope is global/session/local. mysql-connector-java issues exactly
// this on every connect. It returns nil for anything else (mixed plain
// expressions, FROM clauses, SET, ...): those must take the normal path.
// Implicit aliases (SELECT @@x y) are not supported; connectors always use
// explicit AS.
func ParseSelectVariableList(query string) []SelectVariableItem {
	q := strings.TrimSpace(query)
	q = selectVarLeadingComment.ReplaceAllString(q, "")
	q = strings.TrimSpace(strings.TrimRight(q, ";"))

	u := strings.ToUpper(q)
	if !strings.HasPrefix(u, "SELECT ") {
		return nil
	}
	body := strings.TrimSpace(q[len("SELECT"):])
	if body == "" {
		return nil
	}

	parts := strings.Split(body, ",")
	items := make([]SelectVariableItem, 0, len(parts))
	for _, part := range parts {
		tokens := strings.Fields(part)
		if len(tokens) == 0 || len(tokens) > 3 {
			return nil
		}
		if !strings.HasPrefix(tokens[0], "@@") {
			return nil // non-@@ expression: not a variable-only SELECT
		}

		item := SelectVariableItem{}
		switch len(tokens) {
		case 1:
		case 3:
			if !strings.EqualFold(tokens[1], "AS") {
				return nil
			}
			item.Alias = tokens[2]
		default:
			return nil
		}

		name := tokens[0][2:]
		lower := strings.ToLower(name)
		for _, scope := range []string{"global.", "session.", "local."} {
			if strings.HasPrefix(lower, scope) {
				item.IsGlobal = scope == "global."
				name = name[len(scope):]
				break
			}
		}
		if !selectVarNamePattern.MatchString(name) {
			return nil
		}
		item.Name = strings.ToLower(name)
		items = append(items, item)
	}
	return items
}

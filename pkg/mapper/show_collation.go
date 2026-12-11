package mapper

import "strings"

// showCollationRows: (Collation, Charset, Id, Default, Compiled, Sortlen).
// Connector/J 5.1's buildCollationMapping runs SHOW COLLATION right after
// loadServerVariables and dies on a rejected query; it builds its
// collationId→charset map from this result and discovers utf8mb4 support
// here (old 5.1 builds have no static utf8mb4 entry). IDs are the real
// MySQL ones; the handshake advertises 45 = utf8mb4_general_ci, so that row
// must be present.
//
// Default uses 'No' (not '') for non-default collations: an A-mode backing
// database turns '' literals into NULL, and a NULL in this column crashed
// MySql.Data 9.x at connect. No zero-length string survives Oracle-compat
// mode, so a non-empty marker is the only mode-proof option; clients test
// == "Yes".
var showCollationRows = [][6]string{
	{"utf8mb4_general_ci", "utf8mb4", "45", "Yes", "Yes", "1"},
	{"utf8mb4_bin", "utf8mb4", "46", "No", "Yes", "1"},
	{"utf8mb4_unicode_ci", "utf8mb4", "224", "No", "Yes", "8"},
	{"utf8mb4_general_mysql500_ci", "utf8mb4", "255", "No", "Yes", "1"},
	{"utf8_general_ci", "utf8", "33", "Yes", "Yes", "1"},
	{"utf8_bin", "utf8", "83", "No", "Yes", "1"},
	{"utf8_unicode_ci", "utf8", "192", "No", "Yes", "8"},
	{"latin1_swedish_ci", "latin1", "8", "Yes", "Yes", "1"},
	{"latin1_bin", "latin1", "47", "No", "Yes", "1"},
	{"latin1_general_ci", "latin1", "48", "No", "Yes", "1"},
	{"ascii_general_ci", "ascii", "11", "Yes", "Yes", "1"},
	{"ascii_bin", "ascii", "65", "No", "Yes", "1"},
	{"binary", "binary", "63", "Yes", "Yes", "1"},
	{"gbk_chinese_ci", "gbk", "28", "Yes", "Yes", "1"},
	{"gbk_bin", "gbk", "87", "No", "Yes", "1"},
}

// BuildShowCollationSQL returns the SHOW COLLATION [LIKE 'pat'] result with
// MySQL's 6-column shape. An empty pattern returns every row.
func BuildShowCollationSQL(likePattern string) (string, []interface{}) {
	var b strings.Builder
	b.WriteString(`SELECT 'utf8mb4_general_ci' AS "Collation", 'utf8mb4' AS "Charset", 45 AS "Id", 'Yes' AS "Default", 'Yes' AS "Compiled", 1 AS "Sortlen"`)
	for _, r := range showCollationRows {
		if r[0] == "utf8mb4_general_ci" {
			continue // already emitted above
		}
		b.WriteString("\nUNION ALL\nSELECT '" + r[0] + "', '" + r[1] + "', " + r[2] + ", '" + r[3] + "', '" + r[4] + "', " + r[5])
	}
	if likePattern != "" {
		b.WriteString("\nWHERE \"Collation\" LIKE $1")
		return b.String(), []interface{}{likePattern}
	}
	return b.String(), nil
}

// showCharsetRows: (Charset, Description, Default collation, Maxlen).
var showCharsetRows = [][4]string{
	{"utf8mb4", "UTF-8 Unicode", "utf8mb4_general_ci", "4"},
	{"utf8", "UTF-8 Unicode", "utf8_general_ci", "3"},
	{"latin1", "cp1252 West European", "latin1_swedish_ci", "1"},
	{"ascii", "US ASCII", "ascii_general_ci", "1"},
	{"binary", "Binary pseudo charset", "binary", "1"},
	{"gbk", "GBK Simplified Chinese", "gbk_chinese_ci", "2"},
}

// BuildShowCharsetSQL returns the SHOW CHARACTER SET / SHOW CHARSET [LIKE
// 'pat'] result with MySQL's 4-column shape. An empty pattern returns
// every row.
func BuildShowCharsetSQL(likePattern string) (string, []interface{}) {
	var b strings.Builder
	b.WriteString(`SELECT 'utf8mb4' AS "Charset", 'UTF-8 Unicode' AS "Description", 'utf8mb4_general_ci' AS "Default collation", 4 AS "Maxlen"`)
	for _, r := range showCharsetRows {
		if r[0] == "utf8mb4" {
			continue
		}
		b.WriteString("\nUNION ALL\nSELECT '" + r[0] + "', '" + r[1] + "', '" + r[2] + "', " + r[3])
	}
	if likePattern != "" {
		b.WriteString("\nWHERE \"Charset\" LIKE $1")
		return b.String(), []interface{}{likePattern}
	}
	return b.String(), nil
}

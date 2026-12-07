package mysql

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// MySQL semantics: inserting NULL (or omitting the column) into an
// AUTO_INCREMENT column makes the server generate the value. nacos (and
// many JDBC apps) issue prepared INSERTs that explicitly list the id column
// with a NULL parameter:
//
//	INSERT INTO his_config_info(id, data_id, ...) VALUES (?, ?, ...)
//
// Forwarded as-is to PostgreSQL, the explicit NULL bypasses the column's
// nextval() default and fails with 23502, rolling back the whole publish
// transaction. The proxy must drop the (column, placeholder) pair when the
// parameter for an auto-increment column is NULL — and must renumber the
// $n placeholders, because removing a middle column shifts every later one.

func TestStripAutoIncrementNullParam(t *testing.T) {
	testCases := []struct {
		name        string
		sql         string
		autoIncrCol string
		args        []interface{}
		wantSQL     string
		wantArgs    []interface{}
	}{
		{
			name:        "null id in middle renumbers later placeholders",
			sql:         `INSERT INTO his_config_info (id, data_id, group_id) VALUES ($1, $2, $3)`,
			autoIncrCol: "id",
			args:        []interface{}{nil, "test-data", "DEFAULT_GROUP"},
			wantSQL:     `INSERT INTO his_config_info (data_id, group_id) VALUES ($1, $2)`,
			wantArgs:    []interface{}{"test-data", "DEFAULT_GROUP"},
		},
		{
			name:        "null id first column",
			sql:         `INSERT INTO config_info (id, data_id) VALUES ($1, $2)`,
			autoIncrCol: "id",
			args:        []interface{}{nil, "x"},
			wantSQL:     `INSERT INTO config_info (data_id) VALUES ($1)`,
			wantArgs:    []interface{}{"x"},
		},
		{
			name:        "null id last column",
			sql:         `INSERT INTO t (data_id, id) VALUES ($1, $2)`,
			autoIncrCol: "id",
			args:        []interface{}{"x", nil},
			wantSQL:     `INSERT INTO t (data_id) VALUES ($1)`,
			wantArgs:    []interface{}{"x"},
		},
		{
			name:        "non-null id kept",
			sql:         `INSERT INTO t (id, data_id) VALUES ($1, $2)`,
			autoIncrCol: "id",
			args:        []interface{}{int64(42), "x"},
			wantSQL:     `INSERT INTO t (id, data_id) VALUES ($1, $2)`,
			wantArgs:    []interface{}{int64(42), "x"},
		},
		{
			name:        "no auto-increment column in list",
			sql:         `INSERT INTO t (data_id, group_id) VALUES ($1, $2)`,
			autoIncrCol: "id",
			args:        []interface{}{"x", "y"},
			wantSQL:     `INSERT INTO t (data_id, group_id) VALUES ($1, $2)`,
			wantArgs:    []interface{}{"x", "y"},
		},
		{
			name:        "double-quoted identifiers",
			sql:         `INSERT INTO "his_config_info" ("id", "data_id") VALUES ($1, $2)`,
			autoIncrCol: "id",
			args:        []interface{}{nil, "x"},
			wantSQL:     `INSERT INTO "his_config_info" ("data_id") VALUES ($1)`,
			wantArgs:    []interface{}{"x"},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			gotSQL, gotArgs, changed := StripAutoIncrementNullParam(tc.sql, tc.args, tc.autoIncrCol)
			assert.Equal(t, tc.wantSQL, gotSQL)
			assert.Equal(t, tc.wantArgs, gotArgs)
			expectChanged := tc.wantSQL != tc.sql
			assert.Equal(t, expectChanged, changed)
		})
	}
}

func TestStripAutoIncrementNullParamNotAnInsert(t *testing.T) {
	// UPDATE / SELECT must never be touched even if they mention the column.
	sql := `UPDATE t SET id = $1 WHERE data_id = $2`
	args := []interface{}{nil, "x"}
	gotSQL, gotArgs, changed := StripAutoIncrementNullParam(sql, args, "id")
	require.False(t, changed)
	assert.Equal(t, sql, gotSQL)
	assert.Equal(t, args, gotArgs)
}

func TestStripAutoIncrementNullParamNoColumnsList(t *testing.T) {
	// INSERT INTO t VALUES (...) without a column list cannot be safely
	// rewritten (column positions unknown): leave untouched.
	sql := `INSERT INTO t VALUES ($1, $2)`
	args := []interface{}{nil, "x"}
	gotSQL, gotArgs, changed := StripAutoIncrementNullParam(sql, args, "id")
	require.False(t, changed)
	assert.Equal(t, sql, gotSQL)
	assert.Equal(t, args, gotArgs)
}

func TestStripAutoIncrementNullParamArgCountMismatch(t *testing.T) {
	// Corrupt input (placeholder count != args): refuse to rewrite.
	sql := `INSERT INTO t (id, data_id) VALUES ($1, $2)`
	args := []interface{}{nil}
	gotSQL, _, changed := StripAutoIncrementNullParam(sql, args, "id")
	require.False(t, changed)
	assert.Equal(t, sql, gotSQL)
}

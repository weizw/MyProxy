package sqlrewrite

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// String-level type conversion must only apply to DDL statements. MySQL
// identifiers collide with type keywords — Azkaban's project_flows has a
// column literally named `json` — and a bare word in a SELECT list is a
// column reference, not a type. Ungated replacement rewrote the query to
// `SELECT ..., jsonb FROM project_flows` and it died with
// `column "jsonb" does not exist`.

func TestConvertTypes_OnlyInDDL(t *testing.T) {
	g := NewPGGenerator()

	testCases := []struct {
		name string
		in   string
		want string
	}{
		{
			"select column named json (Azkaban project_flows)",
			`SELECT project_id, version, flow_id, modified_time, encoding_type, json FROM "project_flows" WHERE project_id=$1 AND version=$2`,
			`SELECT project_id, version, flow_id, modified_time, encoding_type, json FROM "project_flows" WHERE project_id=$1 AND version=$2`,
		},
		{
			"select column named blob",
			`SELECT blob, data FROM t`,
			`SELECT blob, data FROM t`,
		},
		{
			"select column named binary",
			`SELECT binary FROM t`,
			`SELECT binary FROM t`,
		},
		{
			"where clause on json column",
			`SELECT * FROM t WHERE json IS NOT NULL AND blob IS NOT NULL`,
			`SELECT * FROM t WHERE json IS NOT NULL AND blob IS NOT NULL`,
		},
		{
			"insert into column named json",
			`INSERT INTO t (json) VALUES ('{}')`,
			`INSERT INTO t (json) VALUES ('{}')`,
		},
		{
			"update column named json",
			`UPDATE t SET json='{}' WHERE id=$1`,
			`UPDATE t SET json='{}' WHERE id=$1`,
		},
		{
			"json function in select untouched",
			`SELECT JSON_EXTRACT(doc, '$.a') FROM t`,
			`SELECT JSON_EXTRACT(doc, '$.a') FROM t`,
		},
		{
			"create table json column still converts",
			`CREATE TABLE t (id INT, data JSON)`,
			`CREATE TABLE t (id INT, data JSONB)`,
		},
		{
			"create table blob column still converts",
			`CREATE TABLE t (id INT, payload BLOB)`,
			`CREATE TABLE t (id INT, payload BYTEA)`,
		},
		{
			"alter table add json column converts",
			`ALTER TABLE t ADD COLUMN data JSON`,
			`ALTER TABLE t ADD COLUMN data JSONB`,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, g.convertTypes(tc.in))
		})
	}
}

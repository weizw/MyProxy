package mysql

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// extractInsertTableName feeds auto-increment detection: a wrong table
// name makes GetAutoIncrementColumn miss, the INSERT then runs without
// RETURNING, the OK packet's insert_id stays 0, and Connector/J
// getGeneratedKeys breaks — observed in production as nacos rolling back
// "insert config_info fail" right after a successful INSERT.
func TestExtractInsertTableName(t *testing.T) {
	testCases := []struct {
		name string
		sql  string
		want string
	}{
		{
			// nacos / mysql CLI send this form: no space before the column
			// list. The old whitespace-splitting returned
			// "config_info(data_id,group_id,..." for it.
			"no space before column list",
			"INSERT INTO config_info(data_id,group_id) VALUES('a','b')",
			"config_info",
		},
		{
			"space before column list",
			"INSERT INTO config_info (data_id, group_id) VALUES('a','b')",
			"config_info",
		},
		{
			"lowercase keywords",
			"insert into config_info(data_id) VALUES('a')",
			"config_info",
		},
		{
			"no column list",
			"INSERT INTO config_info VALUES('a')",
			"config_info",
		},
		{
			"leading whitespace",
			"  INSERT INTO config_info(data_id) VALUES('a')",
			"config_info",
		},
		{
			"backtick quoted with db qualifier",
			"INSERT INTO `nacos`.`config_info`(`id`) VALUES(1)",
			"config_info",
		},
		{
			"double-quoted with db qualifier",
			`INSERT INTO "nacos"."config_info"("id") VALUES(1)`,
			"config_info",
		},
		{
			"backtick quoted bare",
			"INSERT INTO `config_info`(id) VALUES(1)",
			"config_info",
		},
		{
			"newline after table name",
			"INSERT INTO\n  config_info\n(data_id) VALUES('a')",
			"config_info",
		},
		{
			"insert ignore with column list",
			"INSERT IGNORE INTO config_info(data_id) VALUES('a')",
			"config_info",
		},
		{
			"not an insert",
			"UPDATE config_info SET x = 1",
			"",
		},
		{
			"nothing after keywords",
			"INSERT INTO",
			"",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, extractInsertTableName(tc.sql))
		})
	}
}

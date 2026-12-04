package mapper

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// MySQL clients qualify table references with the current database
// (`SELECT * FROM `td_merchant`.`users``); PostgreSQL would read the
// qualifier as a schema (which does not exist — the tables live on the
// connection's search_path), so the qualifier must be stripped when it
// names the session database. Verifiers in the field: Navicat's table
// viewer sends exactly this form on every open.

func TestStripCurrentDatabasePrefix(t *testing.T) {
	const db = "td_merchant"

	testCases := []struct {
		name string
		sql  string
		want string
	}{
		// Rewritten (canonical double-quoted) form.
		{"select from double-quoted",
			`SELECT * FROM "td_merchant"."merchants_appid" WHERE id = 1`,
			`SELECT * FROM "merchants_appid" WHERE id = 1`},
		// Raw client (backtick / bare) forms.
		{"select from backticked",
			"SELECT * FROM `td_merchant`.`merchants_appid` LIMIT 1000",
			"SELECT * FROM `merchants_appid` LIMIT 1000"},
		{"select from bare",
			"SELECT * FROM td_merchant.merchants_appid",
			"SELECT * FROM merchants_appid"},
		{"lowercase keyword",
			"select * from `td_merchant`.`t`",
			"select * from `t`"},
		{"insert into",
			"INSERT INTO `td_merchant`.`t` (a) VALUES (1)",
			"INSERT INTO `t` (a) VALUES (1)"},
		{"update",
			"UPDATE `td_merchant`.`t` SET a = 1",
			"UPDATE `t` SET a = 1"},
		{"delete from",
			"DELETE FROM `td_merchant`.`t` WHERE a = 1",
			"DELETE FROM `t` WHERE a = 1"},
		{"join",
			"SELECT * FROM `a` JOIN `td_merchant`.`t` ON a.id = t.id",
			"SELECT * FROM `a` JOIN `t` ON a.id = t.id"},
		{"comma list",
			"SELECT * FROM `a`, `td_merchant`.`t`",
			"SELECT * FROM `a`, `t`"},
		{"truncate",
			"TRUNCATE `td_merchant`.`t`",
			"TRUNCATE `t`"},
		{"alter table",
			"ALTER TABLE `td_merchant`.`t` ADD COLUMN b INT",
			"ALTER TABLE `t` ADD COLUMN b INT"},
		{"describe backticked",
			"DESCRIBE `td_merchant`.`t`",
			"DESCRIBE `t`"},
		{"desc bare",
			"DESC td_merchant.t",
			"DESC t"},
		{"show create table",
			"SHOW CREATE TABLE `td_merchant`.`t`",
			"SHOW CREATE TABLE `t`"},
		{"show columns from",
			"SHOW FULL COLUMNS FROM `td_merchant`.`t`",
			"SHOW FULL COLUMNS FROM `t`"},
		{"newline after keyword",
			"SELECT *\nFROM\n  `td_merchant`.`t`",
			"SELECT *\nFROM\n  `t`"},
		// Must NOT be rewritten:
		{"other database untouched",
			"SELECT * FROM `otherdb`.`t`",
			"SELECT * FROM `otherdb`.`t`"},
		{"schema-qualified stays when db differs",
			"SELECT * FROM `public`.`t`",
			"SELECT * FROM `public`.`t`"},
		{"no qualifier untouched",
			"SELECT * FROM `td_merchant_users`",
			"SELECT * FROM `td_merchant_users`"},
		{"prefix-lookalike untouched",
			"SELECT * FROM `td_merchant_extra`.`t`",
			"SELECT * FROM `td_merchant_extra`.`t`"},
		{"show tables from db has no dot form",
			"SHOW TABLES FROM `td_merchant`",
			"SHOW TABLES FROM `td_merchant`"},
		{"show table status from db",
			"SHOW TABLE STATUS FROM `td_merchant`",
			"SHOW TABLE STATUS FROM `td_merchant`"},
		{"column refs after strip keep table part",
			"SELECT `td_merchant`.`t`.`id` FROM `td_merchant`.`t`",
			"SELECT `td_merchant`.`t`.`id` FROM `t`"},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, StripCurrentDatabasePrefix(tc.sql, db))
		})
	}
}

func TestStripCurrentDatabasePrefix_EmptyDatabase(t *testing.T) {
	sql := "SELECT * FROM `td_merchant`.`t`"
	assert.Equal(t, sql, StripCurrentDatabasePrefix(sql, ""))
}

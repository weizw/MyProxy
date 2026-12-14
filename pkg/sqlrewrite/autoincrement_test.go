package sqlrewrite

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// MySQL AUTO_INCREMENT must become a PostgreSQL self-generating type so
// INSERTs omitting the id column work. The verifier in the field: nacos's
// schema uses `id bigint NOT NULL AUTO_INCREMENT` (NOT NULL between the
// type and AUTO_INCREMENT) — tables created through the proxy with the
// old adjacent-substring conversion kept the AUTO_INCREMENT keyword (a PG
// syntax error) or, after manual fixing, silently lost self-generation,
// and every nacos INSERT then failed with 23502 (null value in column
// "id" violates not-null constraint).

func TestRewrite_CreateTableAutoIncrement(t *testing.T) {
	r := NewRewriter(true)

	testCases := []struct {
		name     string
		ddl      string
		wantType string
	}{
		{
			name:     "int adjacent",
			ddl:      "CREATE TABLE t (id INT AUTO_INCREMENT PRIMARY KEY, name VARCHAR(10))",
			wantType: "SERIAL",
		},
		{
			name:     "bigint not-null between (nacos form)",
			ddl:      "CREATE TABLE t (id BIGINT NOT NULL AUTO_INCREMENT PRIMARY KEY, name VARCHAR(10))",
			wantType: "BIGSERIAL",
		},
		{
			name:     "int not-null between",
			ddl:      "CREATE TABLE t (id INT NOT NULL AUTO_INCREMENT, name VARCHAR(10))",
			wantType: "SERIAL",
		},
		{
			name:     "bigint null then auto_increment",
			ddl:      "CREATE TABLE t (id BIGINT NULL AUTO_INCREMENT, name VARCHAR(10))",
			wantType: "BIGSERIAL",
		},
		{
			name:     "smallint variant",
			ddl:      "CREATE TABLE t (id SMALLINT NOT NULL AUTO_INCREMENT, name VARCHAR(10))",
			wantType: "SMALLSERIAL",
		},
		{
			name:     "unsigned int becomes bigserial",
			ddl:      "CREATE TABLE t (id INT UNSIGNED NOT NULL AUTO_INCREMENT, name VARCHAR(10))",
			wantType: "BIGSERIAL",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			pgSQL, err := r.Rewrite(context.Background(), tc.ddl)
			require.NoError(t, err)
			assert.Contains(t, pgSQL, tc.wantType)
			assert.NotContains(t, pgSQL, "AUTO_INCREMENT")
		})
	}
}

func TestRewrite_CreateTableAutoIncrementTableOption(t *testing.T) {
	r := NewRewriter(true)

	// MySQL table option `AUTO_INCREMENT = 1` (initial value) is not valid
	// PostgreSQL and must be dropped alongside ENGINE etc.
	ddl := "CREATE TABLE t (id INT NOT NULL AUTO_INCREMENT, name VARCHAR(10)) AUTO_INCREMENT=1 ENGINE=InnoDB"
	pgSQL, err := r.Rewrite(context.Background(), ddl)
	require.NoError(t, err)
	assert.Contains(t, pgSQL, "SERIAL")
	assert.NotContains(t, pgSQL, "AUTO_INCREMENT")
	assert.NotContains(t, pgSQL, "InnoDB")
}

func TestRewrite_InsertOmitIdOnSerialTable(t *testing.T) {
	// The end-to-end expectation: after the table has a serial/identity id,
	// an INSERT omitting id must pass through unchanged (PG generates it).
	r := NewRewriter(true)

	sql := "INSERT INTO config_info(data_id,group_id,content) VALUES('a','b','c')"
	pgSQL, err := r.Rewrite(context.Background(), sql)
	require.NoError(t, err)
	assert.Contains(t, pgSQL, `"data_id"`)
	// No standalone "id" column in the column list (quoted form; data_id
	// contains the substring 'id' but not the quoted "id").
	assert.NotContains(t, pgSQL, `"id"`)
}

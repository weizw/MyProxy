package mysql

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// The INSERT RETURNING clause must quote the auto-increment column.
// The schema cache returns the catalog's stored casing ("Id" in td_conf —
// camelCase, stored quoted); emitting it bare let PostgreSQL fold it to
// lowercase `id`, which does not exist against the quoted-stored "Id"
// (observed: `column "id" does not exist` on every td_conf INSERT).
// Databases with lowercase auto-increment columns (nacos id, azkaban nid)
// survived because folding matched; camelCase columns exposed the bug.
func TestBuildReturningClause(t *testing.T) {
	assert.Equal(t, ` RETURNING "Id"`, buildReturningClause("Id"))
	assert.Equal(t, ` RETURNING "id"`, buildReturningClause("id"))
	assert.Equal(t, ` RETURNING "nid"`, buildReturningClause("nid"))
	// The column name comes from pg_catalog (information_schema), never
	// client input; a double quote inside cannot occur, but must not
	// silently corrupt SQL if it ever did.
	assert.Equal(t, ` RETURNING "a""b"`, buildReturningClause(`a"b`))
}

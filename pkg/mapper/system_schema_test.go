package mapper

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Vastbase/openGauss exposes many internal schemas (pg_catalog, pg_toast,
// dbe_perf, cstore, snapshot, pkg_service, ...). A MySQL client must never
// see them: MySQL has no such concept, and leaking them polluted GUI
// clients' table listings (e.g. system table gs_auditing_policy showing up
// as a user table).

func TestSystemSchemaExclusionFrag(t *testing.T) {
	frag := systemSchemaExclusionFrag("n.nspname")
	for _, want := range []string{
		"pg_catalog",
		"information_schema",
		"pg_temp_",
		"pg_toast_temp",
		"cstore",
		"snapshot",
		"blockchain",
		"sqladvisor",
		"db4ai",
		"dbe_",
		"pkg_",
		// Vastbase/openGauss MySQL-compat "def" catalog schema: it hosts
		// internal system tables (gs_auditing_policy, ...) that must never
		// surface to MySQL clients.
		"'def'",
		// Vastbase Oracle-compat system schemas observed via SHOW DATABASES
		// on a live deployment (audit, dbms_*, sys, wmsys, xmltype).
		"'sys'",
		"'wmsys'",
		"'xmltype'",
		"'audit'",
		"dbms_",
	} {
		assert.Contains(t, frag, want, "exclusion must cover %s", want)
	}
	// Column reference must be used consistently.
	assert.Contains(t, frag, "n.nspname")
}

func TestIsHiddenSystemSchema(t *testing.T) {
	hidden := []string{
		"def", "DEF",
		"pg_catalog", "information_schema", "pg_toast",
		"cstore", "snapshot", "blockchain", "sqladvisor", "db4ai",
		"dbe_perf", "dbe_pldebugger", "pkg_service", "pkg_util",
		"pg_temp_1", "pg_toast_temp_1",
		// Vastbase Oracle-compat system schemas.
		"sys", "wmsys", "xmltype", "audit",
		"dbms_job", "dbms_alert", "dbms_xplan", "DBMS_LOB",
	}
	for _, name := range hidden {
		assert.True(t, IsHiddenSystemSchema(name), "%s must be hidden", name)
	}

	visible := []string{
		"public", "td_merchant", "nacos", "mydb", "defx", "dbeau",
		// Prefix-lookalikes that must stay visible: exact match for audit,
		// and dbms_ requires the trailing underscore.
		"audit_trail", "dbmerchant",
	}
	for _, name := range visible {
		assert.False(t, IsHiddenSystemSchema(name), "%s must be visible", name)
	}
}

func TestSystemSchemaExclusionAppliedToInfoSchemaEmulations(t *testing.T) {
	tablesSQL, _, handled := buildInfoSchemaSQL("SELECT * FROM information_schema.TABLES")
	require.True(t, handled)
	assert.Contains(t, tablesSQL, systemSchemaExclusionFrag("n.nspname"))

	schemataSQL, _, handled := buildInfoSchemaSQL("SELECT * FROM information_schema.SCHEMATA")
	require.True(t, handled)
	assert.Contains(t, schemataSQL, "pg_catalog")

	columnsSQL, _, handled := buildInfoSchemaSQL("SELECT * FROM information_schema.COLUMNS WHERE TABLE_SCHEMA='public' AND TABLE_NAME='users'")
	require.True(t, handled)
	assert.Contains(t, columnsSQL, systemSchemaExclusionFrag("n.nspname"))

	statsSQL, _, handled := buildInfoSchemaSQL("SELECT * FROM information_schema.STATISTICS WHERE TABLE_SCHEMA='public' AND TABLE_NAME='users'")
	require.True(t, handled)
	assert.Contains(t, statsSQL, systemSchemaExclusionFrag("n.nspname"))

	kcuSQL, _, handled := buildInfoSchemaSQL("SELECT * FROM information_schema.KEY_COLUMN_USAGE")
	require.True(t, handled)
	assert.Contains(t, kcuSQL, systemSchemaExclusionFrag("n.nspname"))
}

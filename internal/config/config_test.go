package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The advertised MySQL version must be configurable: the emulation layer is
// MySQL 5.7-shaped (SHOW, DDL, metadata), so presenting as 8.0 induces
// 8.0-specific client behavior in Connector/J and mysqldump. Older drivers
// in turn connect most reliably to a 5.7 identity.

func TestDefaultConfigMySQLVersion(t *testing.T) {
	cfg := DefaultConfig()
	assert.Equal(t, "5.7.42", cfg.Server.MySQLVersion)
}

func TestLoadConfigMySQLVersionOverride(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	require.NoError(t, os.WriteFile(path, []byte(`
server:
  host: "0.0.0.0"
  port: 3306
  mysql_version: "5.6.51"
`), 0o644))

	cfg, err := LoadConfig(path)
	require.NoError(t, err)
	assert.Equal(t, "5.6.51", cfg.Server.MySQLVersion)
	require.NoError(t, cfg.Validate())
}

func TestValidateRejectsEmptyMySQLVersion(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Server.MySQLVersion = ""
	assert.Error(t, cfg.Validate())
}

// The handshake collation must be configurable. go-mysql's default is 255
// (utf8mb4_0900_ai_ci, a MySQL 8.0 collation): Connector/J 5.1 — used by
// Azkaban and other legacy stacks — has no mapping for it and dies with an
// NPE in getServerCharacterEncoding during the handshake. The default must
// be a collation every driver from 5.1 up knows: 45 = utf8mb4_general_ci.

func TestDefaultConfigCollationID(t *testing.T) {
	cfg := DefaultConfig()
	assert.Equal(t, uint8(45), cfg.Server.MySQLCollationID)
}

func TestLoadConfigCollationIDOverride(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	require.NoError(t, os.WriteFile(path, []byte(`
server:
  host: "0.0.0.0"
  port: 3306
  mysql_collation_id: 33
`), 0o644))

	cfg, err := LoadConfig(path)
	require.NoError(t, err)
	assert.Equal(t, uint8(33), cfg.Server.MySQLCollationID)
	require.NoError(t, cfg.Validate())
}

func TestValidateRejectsZeroCollationID(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Server.MySQLCollationID = 0
	assert.Error(t, cfg.Validate())
}

// Identifier case policies: the cluster runs mixed-casing schemas — nacos
// stores all-lowercase names, td_merchant/td_conf store camelCase — and
// PostgreSQL matches quoted identifiers case-sensitively, so each database
// needs an explicit normalization policy.

func TestIdentifierCasePolicyFor(t *testing.T) {
	c := IdentifierCaseConfig{
		Mode: "catalog",
		Databases: map[string]string{
			"nacos":      "lowercase",
			"td_merchant": "catalog",
			"td_conf":    "preserve",
		},
	}
	assert.Equal(t, "lowercase", c.PolicyFor("nacos"))
	assert.Equal(t, "preserve", c.PolicyFor("td_conf"))
	assert.Equal(t, "catalog", c.PolicyFor("td_merchant"))
	// Unlisted databases fall back to Mode.
	assert.Equal(t, "catalog", c.PolicyFor("td_log"))
	// Empty config defaults to catalog.
	var empty IdentifierCaseConfig
	assert.Equal(t, "catalog", empty.PolicyFor("anything"))
}

func TestIdentifierCaseValidate(t *testing.T) {
	assert.NoError(t, IdentifierCaseConfig{}.Validate())
	assert.NoError(t, IdentifierCaseConfig{
		Mode:      "lowercase",
		Databases: map[string]string{"nacos": "catalog"},
	}.Validate())
	assert.Error(t, IdentifierCaseConfig{
		Databases: map[string]string{"x": "folding"},
	}.Validate())
	assert.Error(t, IdentifierCaseConfig{Mode: "shout"}.Validate())
}

func TestIdentifierCaseBuildResolver(t *testing.T) {
	// Catalog engine: nacos has lowercase id, td_conf has camelCase Id.
	catalog := func(database, lowercased string) (string, bool) {
		switch {
		case database == "nacos" && lowercased == "id":
			return "id", true
		case database == "td_conf" && lowercased == "id":
			return "Id", true
		}
		return "", false
	}
	c := IdentifierCaseConfig{
		Mode: "catalog",
		Databases: map[string]string{
			"nacos":   "lowercase",
			"td_merchant": "catalog",
			"td_x":    "preserve",
		},
	}
	resolve := c.BuildResolver("td_merchant", catalog)

	// lowercase policy: any spelling folds, no catalog consulted.
	exact, ok := resolve("nacos", "id")
	assert.True(t, ok)
	assert.Equal(t, "id", exact)
	exact, ok = resolve("nacos", "whatever")
	assert.True(t, ok)
	assert.Equal(t, "whatever", exact)

	// catalog policy (td_merchant, the defaultDB too): engine consulted.
	exact, ok = resolve("td_conf", "id")
	assert.True(t, ok)
	assert.Equal(t, "Id", exact)
	_, ok = resolve("td_merchant", "id")
	assert.False(t, ok) // td_merchant catalog has no lowercase id in this fake

	// preserve policy: never resolved.
	_, ok = resolve("td_x", "id")
	assert.False(t, ok)

	// Empty database falls back to the configured default (td_merchant).
	_, ok = resolve("", "id")
	assert.False(t, ok)
}

func TestIdentifierCaseBuildResolverNilCatalog(t *testing.T) {
	c := IdentifierCaseConfig{Mode: "catalog"}
	resolve := c.BuildResolver("db", nil)
	_, ok := resolve("db", "id")
	assert.False(t, ok)
}

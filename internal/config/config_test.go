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

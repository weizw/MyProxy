package config

import (
	"fmt"
	"os"
	"time"

	"gopkg.in/yaml.v3"
)

type Config struct {
	Server         ServerConfig         `yaml:"server"`
	Postgres       PostgresConfig       `yaml:"postgres"`
	Auth           AuthConfig           `yaml:"auth"`
	Security       SecurityConfig       `yaml:"security"`
	SQLRewrite     SQLRewriteConfig     `yaml:"sql_rewrite"`
	Observability  ObservabilityConfig  `yaml:"observability"`
	SchemaCache    SchemaCacheConfig    `yaml:"schema_cache"`
	IdentifierCase IdentifierCaseConfig `yaml:"identifier_case"`
	Binlog         BinlogConfig         `yaml:"binlog"`
}

// Identifier case policies. The cluster runs mixed-casing schemas: nacos
// stores all-lowercase names (its DDL is lowercase), while td_merchant /
// td_conf / td_log store camelCase ("Id", "CreateTime") and are consumed
// by both Java (Connector/J) and .NET (MySql.Data/NPoco) clients whose
// generated SQL casing follows their own conventions. PostgreSQL matches
// quoted identifiers case-sensitively, so each database needs an
// explicit policy for how the rewriter normalizes identifiers.
const (
	// CasePolicyCatalog resolves identifiers against the target
	// database's pg_catalog, mapping any client spelling to the stored
	// casing. The robust default.
	CasePolicyCatalog = "catalog"
	// CasePolicyPreserve keeps the client's casing verbatim.
	CasePolicyPreserve = "preserve"
	// CasePolicyLowercase folds every quoted identifier to lowercase —
	// correct and cheap when the whole database stores lowercase names.
	CasePolicyLowercase = "lowercase"
)

// IdentifierCaseConfig declares per-database identifier case policies.
type IdentifierCaseConfig struct {
	// Mode is the policy for databases not listed in Databases.
	// Empty defaults to catalog.
	Mode string `yaml:"mode"`
	// Databases maps a PG database name to its policy, overriding Mode.
	Databases map[string]string `yaml:"databases"`
}

// PolicyFor returns the policy for a database ("" falls back to Mode).
func (c IdentifierCaseConfig) PolicyFor(database string) string {
	if p, ok := c.Databases[database]; ok {
		return p
	}
	if c.Mode != "" {
		return c.Mode
	}
	return CasePolicyCatalog
}

// Validate checks the declared policies.
func (c IdentifierCaseConfig) Validate() error {
	for db, p := range c.Databases {
		switch p {
		case CasePolicyCatalog, CasePolicyPreserve, CasePolicyLowercase:
		default:
			return fmt.Errorf("identifier_case.databases[%s]: unknown policy %q (want %s|%s|%s)",
				db, p, CasePolicyCatalog, CasePolicyPreserve, CasePolicyLowercase)
		}
	}
	switch c.Mode {
	case "", CasePolicyCatalog, CasePolicyPreserve, CasePolicyLowercase:
	default:
		return fmt.Errorf("identifier_case.mode: unknown policy %q (want %s|%s|%s)",
			c.Mode, CasePolicyCatalog, CasePolicyPreserve, CasePolicyLowercase)
	}
	return nil
}

// BuildResolver combines the per-database policies with a catalog lookup
// (the engine behind CasePolicyCatalog) into the resolver the rewriter
// consults. defaultDB substitutes for an empty database (sessions before
// their first database switch); a nil catalog keeps catalog policy
// degenerate (miss → client casing preserved).
func (c IdentifierCaseConfig) BuildResolver(
	defaultDB string,
	catalog func(database, lowercased string) (string, bool),
) func(database, lowercased string) (string, bool) {
	return func(database, lowercased string) (string, bool) {
		if database == "" {
			database = defaultDB
		}
		switch c.PolicyFor(database) {
		case CasePolicyPreserve:
			return "", false
		case CasePolicyLowercase:
			return lowercased, true
		default: // CasePolicyCatalog
			if catalog == nil {
				return "", false
			}
			return catalog(database, lowercased)
		}
	}
}

type ServerConfig struct {
	Host           string        `yaml:"host"`
	Port           int           `yaml:"port"`
	MySQLVersion    string        `yaml:"mysql_version"`
	MySQLCollationID uint8        `yaml:"mysql_collation_id"`
	MaxConnections  int           `yaml:"max_connections"`
	MaxPacketSize  int64         `yaml:"max_packet_size"`
	ReadTimeout    time.Duration `yaml:"read_timeout"`
	WriteTimeout   time.Duration `yaml:"write_timeout"`
}

type PostgresConfig struct {
	Host           string `yaml:"host"`
	Port           int    `yaml:"port"`
	Database       string `yaml:"database"`
	User           string `yaml:"user"`
	Password       string `yaml:"password"`
	MaxPoolSize    int    `yaml:"max_pool_size"`
	ConnectionMode string `yaml:"connection_mode"`
	SSLMode        string `yaml:"ssl_mode"`
}

type AuthConfig struct {
	Mode         string   `yaml:"mode"`
	AllowedUsers []string `yaml:"allowed_users"`
}

type SecurityConfig struct {
	RateLimitPerSecond         int      `yaml:"rate_limit_per_second"`
	MaxConnectionsPerIP        int      `yaml:"max_connections_per_ip"`
	EnableTLS                  bool     `yaml:"enable_tls"`
	TLSCert                    string   `yaml:"tls_cert"`
	TLSKey                     string   `yaml:"tls_key"`
	DangerousCommandsBlacklist []string `yaml:"dangerous_commands_blacklist"`
}

type SQLRewriteConfig struct {
	Enabled     bool   `yaml:"enabled"`
	CustomRules string `yaml:"custom_rules"`
	DebugSQL    bool   `yaml:"debug_sql"` // Enable SQL rewrite debugging (prints original and rewritten SQL)
}

type ObservabilityConfig struct {
	MetricsPort      int    `yaml:"metrics_port"`
	LogLevel         string `yaml:"log_level"`
	LogFormat        string `yaml:"log_format"`
	EnableQueryLog   bool   `yaml:"enable_query_log"`
	RedactParameters bool   `yaml:"redact_parameters"`
	EnableTracing    bool   `yaml:"enable_tracing"`
	TracingEndpoint  string `yaml:"tracing_endpoint"`
}

type SchemaCacheConfig struct {
	Enabled         bool          `yaml:"enabled"`
	TTL             time.Duration `yaml:"ttl"`
	MaxEntries      int           `yaml:"max_entries"`
	InvalidateOnDDL bool          `yaml:"invalidate_on_ddl"`
}

type BinlogConfig struct {
	Enabled       bool          `yaml:"enabled"`
	Dir           string        `yaml:"dir"`
	MaxFileSize   int64         `yaml:"max_file_size"`
	MaxFiles      int           `yaml:"max_files"`
	SyncMode      string        `yaml:"sync_mode"` // async, sync, fsync
	Format        string        `yaml:"format"`    // json, binary
	FlushInterval time.Duration `yaml:"flush_interval"`
	BufferSize    int           `yaml:"buffer_size"`
	LogDDL        bool          `yaml:"log_ddl"`
	LogDML        bool          `yaml:"log_dml"`
	LogSelect     bool          `yaml:"log_select"`
}

func DefaultConfig() *Config {
	return &Config{
		Server: ServerConfig{
			Host:             "0.0.0.0",
			Port:             3306,
			MySQLVersion:     "5.7.42",
			MySQLCollationID: 45, // utf8mb4_general_ci: known to every driver from Connector/J 5.1 up
			MaxConnections:   1000,
			MaxPacketSize:  16777216,
			ReadTimeout:    30 * time.Second,
			WriteTimeout:   30 * time.Second,
		},
		Postgres: PostgresConfig{
			Host:           "localhost",
			Port:           5432,
			Database:       "postgres",
			User:           "postgres",
			Password:       "",
			MaxPoolSize:    100,
			ConnectionMode: "session_affinity",
			SSLMode:        "prefer",
		},
		Auth: AuthConfig{
			Mode:         "pass_through",
			AllowedUsers: []string{},
		},
		Security: SecurityConfig{
			RateLimitPerSecond:  1000,
			MaxConnectionsPerIP: 10,
			EnableTLS:           false,
			TLSCert:             "",
			TLSKey:              "",
			DangerousCommandsBlacklist: []string{
				"COM_BINLOG_DUMP",
				"FLUSH PRIVILEGES",
			},
		},
		SQLRewrite: SQLRewriteConfig{
			Enabled:     true,
			CustomRules: "",
			DebugSQL:    false,
		},
		Observability: ObservabilityConfig{
			MetricsPort:      9090,
			LogLevel:         "info",
			LogFormat:        "json",
			EnableQueryLog:   false,
			RedactParameters: true,
			EnableTracing:    false,
			TracingEndpoint:  "localhost:4318",
		},
		SchemaCache: SchemaCacheConfig{
			Enabled:         true,
			TTL:             5 * time.Minute,
			MaxEntries:      10000,
			InvalidateOnDDL: true,
		},
		Binlog: BinlogConfig{
			Enabled:       true,
			Dir:           "./data/binlog",
			MaxFileSize:   100 * 1024 * 1024, // 100MB
			MaxFiles:      10,
			SyncMode:      "async",
			Format:        "json",
			FlushInterval: 1 * time.Second,
			BufferSize:    64 * 1024, // 64KB
			LogDDL:        true,
			LogDML:        true,
			LogSelect:     false,
		},
	}
}

func LoadConfig(path string) (*Config, error) {
	cfg := DefaultConfig()

	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return cfg, nil
		}
		return nil, fmt.Errorf("failed to read config file: %w", err)
	}

	if err := yaml.Unmarshal(data, cfg); err != nil {
		return nil, fmt.Errorf("failed to parse config file: %w", err)
	}

	return cfg, nil
}

func (c *Config) Validate() error {
	if c.Server.Port < 1 || c.Server.Port > 65535 {
		return fmt.Errorf("invalid server port: %d", c.Server.Port)
	}

	if c.Server.MaxConnections < 1 {
		return fmt.Errorf("max_connections must be at least 1")
	}

	if c.Server.MySQLVersion == "" {
		return fmt.Errorf("mysql_version is required")
	}

	// Collation 0 is never valid on the wire; go-mysql's 255 default
	// (utf8mb4_0900_ai_ci) is rejected here only via the explicit default —
	// 45 keeps Connector/J 5.1 (Azkaban) from NPE-ing during the handshake.
	if c.Server.MySQLCollationID == 0 {
		return fmt.Errorf("mysql_collation_id must be set (45 = utf8mb4_general_ci, 33 = utf8_general_ci)")
	}

	if c.Server.MaxPacketSize < 1024 {
		return fmt.Errorf("max_packet_size must be at least 1024 bytes")
	}

	if c.Postgres.Host == "" {
		return fmt.Errorf("postgres host is required")
	}

	if c.Postgres.Port < 1 || c.Postgres.Port > 65535 {
		return fmt.Errorf("invalid postgres port: %d", c.Postgres.Port)
	}

	if c.Postgres.MaxPoolSize < 1 {
		return fmt.Errorf("postgres max_pool_size must be at least 1")
	}

	if c.Auth.Mode != "pass_through" && c.Auth.Mode != "proxy_auth" {
		return fmt.Errorf("invalid auth mode: %s (must be 'pass_through' or 'proxy_auth')", c.Auth.Mode)
	}

	if c.Security.EnableTLS {
		if c.Security.TLSCert == "" || c.Security.TLSKey == "" {
			return fmt.Errorf("tls_cert and tls_key are required when enable_tls is true")
		}
	}

	if err := c.IdentifierCase.Validate(); err != nil {
		return err
	}

	return nil
}

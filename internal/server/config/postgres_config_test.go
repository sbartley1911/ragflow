package config

import (
	"testing"

	"github.com/spf13/viper"
)

func TestPostgresMetadataConfig(t *testing.T) {
	t.Setenv("DB_TYPE", "postgres")
	v := viper.New()
	v.Set("postgres", map[string]any{
		"name": "ragflow_test", "user": "tester", "password": "test-only",
		"host": "pg-test", "port": 5433, "ssl_mode": "verify-full",
		"max_connections": 27,
	})
	cfg := &Config{}
	if err := cfg.ParseGeneralConfig(v); err != nil {
		t.Fatal(err)
	}
	if err := cfg.ParseDatabaseConfig(v); err != nil {
		t.Fatal(err)
	}
	if err := cfg.GetEnvironments(); err != nil {
		t.Fatal(err)
	}
	if cfg.DatabaseType() != "postgres" {
		t.Fatalf("database type = %q", cfg.DatabaseType())
	}
	pg := cfg.GetPostgresConfig()
	if pg.DatabaseName != "ragflow_test" || pg.Host != "pg-test" || pg.Port != 5433 || pg.SSLMode != "verify-full" || pg.MaxConnections != 27 {
		t.Fatalf("postgres config was not parsed: %+v", pg.ExportConfigs())
	}
}

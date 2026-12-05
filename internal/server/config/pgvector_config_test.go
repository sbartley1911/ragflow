package config

import (
	"testing"

	"github.com/spf13/viper"
)

func TestPGVectorConfigAndSelection(t *testing.T) {
	v := viper.New()
	c := &Config{}
	if err := c.ParseDocEngineConfig(v); err != nil {
		t.Fatal(err)
	}
	if got := c.GetPGVectorConfig(); got.Host != "localhost" || got.Port != 5432 || got.DBName != "ragflow" {
		t.Fatalf("defaults: %#v", got)
	}
	v.Set("pgvector", map[string]interface{}{"host": "pg-test", "port": 15432, "user": "u",
		"password": "test-value", "db_name": "docs", "ssl_mode": "verify-full"})
	if err := c.ParseDocEngineConfig(v); err != nil {
		t.Fatal(err)
	}
	got := c.GetPGVectorConfig()
	if got.Host != "pg-test" || got.Port != 15432 || got.User != "u" || got.Password != "test-value" ||
		got.DBName != "docs" || got.SSLMode != "verify-full" {
		t.Fatalf("overrides: %#v", got)
	}
	for _, key := range []string{"host", "port", "user", "password", "db_name", "ssl_mode"} {
		if _, ok := got.ExportConfigs()[key]; !ok {
			t.Fatalf("missing %s", key)
		}
	}
	t.Setenv("DOC_ENGINE", "pgvector")
	selected := &Config{}
	if err := selected.GetEnvironments(); err != nil {
		t.Fatal(err)
	}
	if selected.DocEngineType() != "pgvector" {
		t.Fatal(selected.DocEngineType())
	}
}

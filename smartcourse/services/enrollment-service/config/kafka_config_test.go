package config

import (
	"reflect"
	"testing"
)

func TestLoadKafkaConfig(t *testing.T) {
	t.Run("unset means disabled", func(t *testing.T) {
		t.Setenv("KAFKA_BROKERS", "")
		t.Setenv("SCHEMA_REGISTRY_URL", "")
		cfg, err := loadKafkaConfig()
		if err != nil || cfg.Enabled() {
			t.Fatalf("got %+v, %v; want disabled and no error", cfg, err)
		}
	})
	t.Run("registry alone is ignored", func(t *testing.T) {
		t.Setenv("KAFKA_BROKERS", "")
		t.Setenv("SCHEMA_REGISTRY_URL", "http://registry:8081")
		cfg, err := loadKafkaConfig()
		if err != nil || cfg.Enabled() {
			t.Fatalf("got %+v, %v; want disabled and no error", cfg, err)
		}
	})
	t.Run("brokers without registry fail", func(t *testing.T) {
		t.Setenv("KAFKA_BROKERS", "kafka:9092")
		t.Setenv("SCHEMA_REGISTRY_URL", "")
		if _, err := loadKafkaConfig(); err == nil {
			t.Fatal("want an error naming SCHEMA_REGISTRY_URL")
		}
	})
	t.Run("both set", func(t *testing.T) {
		t.Setenv("KAFKA_BROKERS", " a:9092, b:9092 ,")
		t.Setenv("SCHEMA_REGISTRY_URL", "http://registry:8081")
		cfg, err := loadKafkaConfig()
		if err != nil || !cfg.Enabled() {
			t.Fatalf("got %+v, %v", cfg, err)
		}
		if !reflect.DeepEqual(cfg.Brokers, []string{"a:9092", "b:9092"}) || cfg.SchemaRegistryURL != "http://registry:8081" {
			t.Fatalf("got %+v", cfg)
		}
	})
}

package config

import (
	"errors"
	"strings"
)

// KafkaConfig selects how this service's outbox events are published. With no
// brokers the relay logs them instead (the fallback for local runs).
type KafkaConfig struct {
	Brokers           []string
	SchemaRegistryURL string
}

// Enabled reports whether events go to Kafka.
func (k KafkaConfig) Enabled() bool { return len(k.Brokers) > 0 }

// loadKafkaConfig reads KAFKA_BROKERS (comma separated) and
// SCHEMA_REGISTRY_URL. Brokers without a registry is a configuration error;
// whether either is reachable is not checked here.
func loadKafkaConfig() (KafkaConfig, error) {
	var brokers []string
	for _, b := range strings.Split(getEnv("KAFKA_BROKERS", ""), ",") {
		if b = strings.TrimSpace(b); b != "" {
			brokers = append(brokers, b)
		}
	}
	registry := strings.TrimSpace(getEnv("SCHEMA_REGISTRY_URL", ""))
	if len(brokers) > 0 && registry == "" {
		return KafkaConfig{}, errors.New("SCHEMA_REGISTRY_URL is required when KAFKA_BROKERS is set (unset KAFKA_BROKERS to log events instead of publishing them)")
	}
	return KafkaConfig{Brokers: brokers, SchemaRegistryURL: registry}, nil
}

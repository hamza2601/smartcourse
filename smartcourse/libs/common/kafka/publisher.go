// Package kafka publishes outbox events to Kafka. Each event becomes one
// record: the topic is "<aggregate_type>-events", the key is the aggregate ID
// (so one aggregate's events stay in order within a partition), the value is
// the JSON payload in the Confluent wire format (magic byte, 4-byte schema ID,
// payload) and the headers describe the event.
//
// The package never reads the environment; callers pass a Config.
package kafka

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/sr"

	"smartcourse/libs/common/outbox"
)

// DefaultPublishTimeout bounds one Publish call. It stays well inside the
// relay's batch timeout.
const DefaultPublishTimeout = 10 * time.Second

// Config configures a Publisher.
type Config struct {
	// Brokers are the Kafka seed brokers (host:port). Required.
	Brokers []string
	// SchemaRegistryURL is the Confluent Schema Registry base URL. Required.
	SchemaRegistryURL string
	// Source names the producing service; it is sent in the "source" header.
	Source string
	// Schemas maps an event type to its JSON Schema document. Every event
	// type the service emits needs an entry; publishing any other type fails.
	Schemas map[string]string
	// PublishTimeout bounds one Publish call; zero means DefaultPublishTimeout.
	PublishTimeout time.Duration
}

// producer is the part of *kgo.Client the Publisher uses.
type producer interface {
	ProduceSync(ctx context.Context, rs ...*kgo.Record) kgo.ProduceResults
	Close()
}

// registry is the part of *sr.Client the Publisher uses.
type registry interface {
	CreateSchema(ctx context.Context, subject string, s sr.Schema) (sr.SubjectSchema, error)
}

// Publisher implements outbox.Publisher on top of Kafka. Publish returns nil
// only once the broker has acknowledged the record (acks=all, idempotent
// producer), so the relay marks a row processed only after the ack.
type Publisher struct {
	producer producer
	registry registry
	source   string
	schemas  map[string]string
	timeout  time.Duration

	mu  sync.Mutex
	ids map[string]int // subject -> registered schema ID
}

var _ outbox.Publisher = (*Publisher)(nil)

// NewPublisher validates cfg and builds a Publisher. It does not contact the
// broker or the registry: both connect lazily, so a service starts even when
// they are down and Publish fails (and the relay retries) until they are up.
func NewPublisher(cfg Config) (*Publisher, error) {
	if len(cfg.Brokers) == 0 {
		return nil, errors.New("kafka: at least one broker is required")
	}
	if cfg.SchemaRegistryURL == "" {
		return nil, errors.New("kafka: a schema registry URL is required")
	}
	if cfg.Source == "" {
		return nil, errors.New("kafka: a source name is required")
	}
	if len(cfg.Schemas) == 0 {
		return nil, errors.New("kafka: at least one schema is required")
	}

	client, err := kgo.NewClient(
		kgo.SeedBrokers(cfg.Brokers...),
		kgo.ClientID(cfg.Source),
		kgo.RequiredAcks(kgo.AllISRAcks()),
		// A record the broker has not acknowledged in time fails instead of
		// waiting forever; the relay retries it.
		kgo.RecordDeliveryTimeout(timeoutOrDefault(cfg.PublishTimeout)),
	)
	if err != nil {
		return nil, fmt.Errorf("kafka: create client: %w", err)
	}
	reg, err := sr.NewClient(sr.URLs(cfg.SchemaRegistryURL))
	if err != nil {
		client.Close()
		return nil, fmt.Errorf("kafka: create schema registry client: %w", err)
	}
	return newPublisher(client, reg, cfg), nil
}

func newPublisher(p producer, r registry, cfg Config) *Publisher {
	return &Publisher{
		producer: p,
		registry: r,
		source:   cfg.Source,
		schemas:  cfg.Schemas,
		timeout:  timeoutOrDefault(cfg.PublishTimeout),
		ids:      make(map[string]int),
	}
}

func timeoutOrDefault(d time.Duration) time.Duration {
	if d <= 0 {
		return DefaultPublishTimeout
	}
	return d
}

// Close flushes nothing (Publish is synchronous) and releases the connections.
func (p *Publisher) Close() { p.producer.Close() }

// Topic returns the topic events of an aggregate type are published to.
func Topic(aggregateType string) string { return aggregateType + "-events" }

// Subject returns the Schema Registry subject for an event type on a topic
// (topic-record-name strategy).
func Subject(topic, eventType string) string { return topic + "-" + eventType }

// Publish sends ev and returns nil only if the broker acknowledged exactly
// that one record. Any other outcome (error, no result, an unexpected number
// of results) is returned as an error.
func (p *Publisher) Publish(ctx context.Context, ev outbox.Event) error {
	topic := Topic(ev.AggregateType)

	schemaID, err := p.schemaID(ctx, topic, ev)
	if err != nil {
		return err
	}
	value, err := frame(schemaID, ev.Payload)
	if err != nil {
		return err
	}

	rec := &kgo.Record{
		Topic:   topic,
		Key:     []byte(ev.AggregateID.String()),
		Value:   value,
		Headers: p.headers(ev),
	}

	ctx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()
	results := p.producer.ProduceSync(ctx, rec)
	if len(results) != 1 {
		return fmt.Errorf("kafka: publish %s %s: expected 1 produce result, got %d", ev.EventType, ev.ID, len(results))
	}
	if err := results[0].Err; err != nil {
		return fmt.Errorf("kafka: publish %s %s to %s: %w", ev.EventType, ev.ID, topic, err)
	}
	return nil
}

// headers is the one place event headers are built. Add new ones (for example
// a traceparent) here and every caller gets them.
func (p *Publisher) headers(ev outbox.Event) []kgo.RecordHeader {
	return []kgo.RecordHeader{
		{Key: "event_id", Value: []byte(ev.ID.String())},
		{Key: "event_type", Value: []byte(ev.EventType)},
		{Key: "aggregate_type", Value: []byte(ev.AggregateType)},
		{Key: "aggregate_id", Value: []byte(ev.AggregateID.String())},
		{Key: "created_at", Value: []byte(ev.CreatedAt.UTC().Format(time.RFC3339Nano))},
		{Key: "source", Value: []byte(p.source)},
	}
}

// schemaID returns the registry ID of the event type's schema, registering it
// on first use. Registering is idempotent in the registry, so a race between
// two publishers or a restart is harmless.
func (p *Publisher) schemaID(ctx context.Context, topic string, ev outbox.Event) (int, error) {
	schema, ok := p.schemas[ev.EventType]
	if !ok {
		return 0, fmt.Errorf("kafka: no schema configured for event type %q", ev.EventType)
	}
	subject := Subject(topic, ev.EventType)

	p.mu.Lock()
	defer p.mu.Unlock()
	if id, ok := p.ids[subject]; ok {
		return id, nil
	}
	ctx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()
	registered, err := p.registry.CreateSchema(ctx, subject, sr.Schema{Schema: schema, Type: sr.TypeJSON})
	if err != nil {
		return 0, fmt.Errorf("kafka: register schema for %s: %w", subject, err)
	}
	p.ids[subject] = registered.ID
	return registered.ID, nil
}

// frame prepends the Confluent wire-format header to payload.
func frame(schemaID int, payload []byte) ([]byte, error) {
	var h sr.ConfluentHeader
	out, err := h.AppendEncode(make([]byte, 0, 5+len(payload)), schemaID, nil)
	if err != nil {
		return nil, fmt.Errorf("kafka: frame payload: %w", err)
	}
	return append(out, payload...), nil
}

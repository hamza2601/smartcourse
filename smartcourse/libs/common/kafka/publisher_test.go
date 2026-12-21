package kafka

import (
	"context"
	"encoding/binary"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/sr"

	"smartcourse/libs/common/outbox"
)

type fakeProducer struct {
	records []*kgo.Record
	// results, when set, replaces the default (one successful result).
	results func(rs []*kgo.Record) kgo.ProduceResults
	closed  bool
}

func (f *fakeProducer) ProduceSync(_ context.Context, rs ...*kgo.Record) kgo.ProduceResults {
	f.records = append(f.records, rs...)
	if f.results != nil {
		return f.results(rs)
	}
	out := make(kgo.ProduceResults, len(rs))
	for i, r := range rs {
		out[i] = kgo.ProduceResult{Record: r}
	}
	return out
}

func (f *fakeProducer) Close() { f.closed = true }

type fakeRegistry struct {
	calls    []string
	nextID   int
	err      error
	registry map[string]int
}

func (f *fakeRegistry) CreateSchema(_ context.Context, subject string, s sr.Schema) (sr.SubjectSchema, error) {
	f.calls = append(f.calls, subject)
	if f.err != nil {
		return sr.SubjectSchema{}, f.err
	}
	if s.Type != sr.TypeJSON {
		return sr.SubjectSchema{}, errors.New("schema type must be JSON")
	}
	if id, ok := f.registry[subject]; ok {
		return sr.SubjectSchema{ID: id}, nil
	}
	if f.registry == nil {
		f.registry = map[string]int{}
	}
	f.nextID++
	f.registry[subject] = f.nextID
	return sr.SubjectSchema{ID: f.nextID}, nil
}

func testEvent(t *testing.T) outbox.Event {
	t.Helper()
	ev, err := outbox.NewEvent("course", uuid.New(), "CoursePublished", map[string]string{"course_id": "c1"})
	if err != nil {
		t.Fatal(err)
	}
	ev.CreatedAt = time.Date(2026, 1, 2, 3, 4, 5, 6000, time.FixedZone("x", 3600))
	return ev
}

func newTestPublisher(p *fakeProducer, r *fakeRegistry) *Publisher {
	return newPublisher(p, r, Config{
		Source:  "course-service",
		Schemas: map[string]string{"CoursePublished": `{"type":"object"}`},
	})
}

func header(t *testing.T, rec *kgo.Record, key string) string {
	t.Helper()
	for _, h := range rec.Headers {
		if h.Key == key {
			return string(h.Value)
		}
	}
	t.Fatalf("header %q missing; have %v", key, rec.Headers)
	return ""
}

func TestPublishBuildsTopicKeyHeadersAndFramedValue(t *testing.T) {
	prod, reg := &fakeProducer{}, &fakeRegistry{}
	pub := newTestPublisher(prod, reg)
	ev := testEvent(t)

	if err := pub.Publish(context.Background(), ev); err != nil {
		t.Fatal(err)
	}
	if len(prod.records) != 1 {
		t.Fatalf("produced %d records, want 1", len(prod.records))
	}
	rec := prod.records[0]

	if rec.Topic != "course-events" {
		t.Errorf("topic = %q, want course-events", rec.Topic)
	}
	if string(rec.Key) != ev.AggregateID.String() {
		t.Errorf("key = %q, want the aggregate id %s", rec.Key, ev.AggregateID)
	}
	if len(reg.calls) != 1 || reg.calls[0] != "course-events-CoursePublished" {
		t.Errorf("registry subjects = %v, want [course-events-CoursePublished]", reg.calls)
	}

	// Confluent wire format: magic byte 0, big-endian schema id, then the payload.
	if rec.Value[0] != 0 {
		t.Errorf("magic byte = %d, want 0", rec.Value[0])
	}
	if id := binary.BigEndian.Uint32(rec.Value[1:5]); id != 1 {
		t.Errorf("schema id = %d, want 1", id)
	}
	if string(rec.Value[5:]) != string(ev.Payload) {
		t.Errorf("payload = %s, want %s", rec.Value[5:], ev.Payload)
	}

	want := map[string]string{
		"event_id":       ev.ID.String(),
		"event_type":     "CoursePublished",
		"aggregate_type": "course",
		"aggregate_id":   ev.AggregateID.String(),
		"created_at":     "2026-01-02T02:04:05.000006Z",
		"source":         "course-service",
	}
	if len(rec.Headers) != len(want) {
		t.Errorf("got %d headers, want %d: %v", len(rec.Headers), len(want), rec.Headers)
	}
	for k, v := range want {
		if got := header(t, rec, k); got != v {
			t.Errorf("header %s = %q, want %q", k, got, v)
		}
	}
}

func TestSchemaIsRegisteredOncePerSubject(t *testing.T) {
	prod, reg := &fakeProducer{}, &fakeRegistry{}
	pub := newTestPublisher(prod, reg)

	for i := 0; i < 3; i++ {
		if err := pub.Publish(context.Background(), testEvent(t)); err != nil {
			t.Fatal(err)
		}
	}
	if len(reg.calls) != 1 {
		t.Fatalf("registry called %d times for one subject, want 1", len(reg.calls))
	}
}

func TestRegistryFailureIsRetriedOnTheNextPublish(t *testing.T) {
	prod, reg := &fakeProducer{}, &fakeRegistry{err: errors.New("registry down")}
	pub := newTestPublisher(prod, reg)

	if err := pub.Publish(context.Background(), testEvent(t)); err == nil || !strings.Contains(err.Error(), "registry down") {
		t.Fatalf("want the registry error, got %v", err)
	}
	if len(prod.records) != 0 {
		t.Fatal("nothing may be produced when the schema could not be registered")
	}

	reg.err = nil
	if err := pub.Publish(context.Background(), testEvent(t)); err != nil {
		t.Fatalf("after the registry recovered: %v", err)
	}
	if len(prod.records) != 1 {
		t.Fatalf("produced %d records, want 1", len(prod.records))
	}
}

func TestUnknownEventTypeIsAnError(t *testing.T) {
	prod, reg := &fakeProducer{}, &fakeRegistry{}
	pub := newTestPublisher(prod, reg)
	ev := testEvent(t)
	ev.EventType = "SomethingElse"

	err := pub.Publish(context.Background(), ev)
	if err == nil || !strings.Contains(err.Error(), "no schema configured") {
		t.Fatalf("want a missing-schema error, got %v", err)
	}
	if len(prod.records) != 0 || len(reg.calls) != 0 {
		t.Fatal("nothing may be sent for an unknown event type")
	}
}

func TestPublishReturnsTheProduceError(t *testing.T) {
	broker := errors.New("broker unavailable")
	prod := &fakeProducer{results: func(rs []*kgo.Record) kgo.ProduceResults {
		return kgo.ProduceResults{{Record: rs[0], Err: broker}}
	}}
	pub := newTestPublisher(prod, &fakeRegistry{})

	if err := pub.Publish(context.Background(), testEvent(t)); !errors.Is(err, broker) {
		t.Fatalf("want the broker error, got %v", err)
	}
}

// A produce call that reports nothing, or more than one record, is an unknown
// outcome and must never be treated as success.
func TestPublishRejectsUnexpectedResultCounts(t *testing.T) {
	for name, results := range map[string]func([]*kgo.Record) kgo.ProduceResults{
		"no results":   func([]*kgo.Record) kgo.ProduceResults { return nil },
		"two results":  func(rs []*kgo.Record) kgo.ProduceResults { return kgo.ProduceResults{{Record: rs[0]}, {Record: rs[0]}} },
		"empty result": func([]*kgo.Record) kgo.ProduceResults { return kgo.ProduceResults{} },
	} {
		t.Run(name, func(t *testing.T) {
			pub := newTestPublisher(&fakeProducer{results: results}, &fakeRegistry{})
			if err := pub.Publish(context.Background(), testEvent(t)); err == nil {
				t.Fatal("an unknown produce outcome returned nil")
			}
		})
	}
}

func TestNewPublisherValidatesConfig(t *testing.T) {
	valid := Config{
		Brokers:           []string{"localhost:1"},
		SchemaRegistryURL: "http://localhost:1",
		Source:            "svc",
		Schemas:           map[string]string{"E": "{}"},
	}
	for name, mutate := range map[string]func(*Config){
		"no brokers":  func(c *Config) { c.Brokers = nil },
		"no registry": func(c *Config) { c.SchemaRegistryURL = "" },
		"no source":   func(c *Config) { c.Source = "" },
		"no schemas":  func(c *Config) { c.Schemas = nil },
	} {
		t.Run(name, func(t *testing.T) {
			cfg := valid
			mutate(&cfg)
			if _, err := NewPublisher(cfg); err == nil {
				t.Fatal("want a config error")
			}
		})
	}

	// An unreachable broker and registry do not fail construction.
	pub, err := NewPublisher(valid)
	if err != nil {
		t.Fatalf("construction must not contact the broker: %v", err)
	}
	pub.Close()
}

func TestCloseClosesTheProducer(t *testing.T) {
	prod := &fakeProducer{}
	newTestPublisher(prod, &fakeRegistry{}).Close()
	if !prod.closed {
		t.Fatal("producer not closed")
	}
}

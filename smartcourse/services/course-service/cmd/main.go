package main

import (
	"context"
	"io"
	"log"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"

	"smartcourse/libs/common/httpserver"
	"smartcourse/libs/common/kafka"
	"smartcourse/libs/common/logger"
	"smartcourse/libs/common/outbox"
	"smartcourse/services/course-service/config"
	"smartcourse/services/course-service/database"
	"smartcourse/services/course-service/persistence"
	"smartcourse/services/course-service/repositories"
	"smartcourse/services/course-service/routes"
	"smartcourse/services/course-service/schemas"
	"smartcourse/services/course-service/worker"
	"smartcourse/services/course-service/workflows"
)

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func run() error {
	cfg, err := config.LoadConfig()
	if err != nil {
		return err
	}

	if err := database.RunLiquibaseMigrations(cfg); err != nil {
		return err
	}

	db, err := database.InitDB(cfg)
	if err != nil {
		return err
	}
	defer db.Close()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	starter := &workflows.PublishStarter{}
	public, internal := routes.SetupCourseServiceRoutes(db.DB, cfg, starter)

	lg := logger.New("course-service")
	publisher, err := newPublisher(cfg, lg)
	if err != nil {
		return err
	}
	if closer, ok := publisher.(io.Closer); ok {
		defer closer.Close()
	}
	relay := &outbox.Relay{
		DB:           db.DB,
		Table:        persistence.OutboxTable,
		Publisher:    publisher,
		PollInterval: cfg.Outbox.PollInterval,
		BatchSize:    cfg.Outbox.BatchSize,
		Logger:       lg,
	}
	relayDone := make(chan struct{})
	go func() {
		defer close(relayDone)
		relay.Run(ctx)
	}()

	activities := workflows.NewPublishActivities(
		repositories.NewCourseRepository(db.DB),
		repositories.NewContentRepository(db.DB),
		lg,
	)
	workerDone := make(chan struct{})
	go func() {
		defer close(workerDone)
		worker.Run(ctx, cfg.Temporal, activities, starter, lg)
	}()

	log.Printf("Course Service: public API on :%s, internal API on :%s", cfg.Port, cfg.InternalPort)
	err = httpserver.Run(ctx,
		&http.Server{Addr: ":" + cfg.Port, Handler: public},
		&http.Server{Addr: ":" + cfg.InternalPort, Handler: internal},
	)
	// Stop the relay and the Temporal worker too when a server failed before
	// any shutdown signal, and let them finish before the DB is closed.
	stop()
	<-relayDone
	<-workerDone
	return err
}

// newPublisher returns the Kafka publisher when KAFKA_BROKERS is set, and the
// logging publisher otherwise. The Kafka client connects lazily, so an
// unreachable broker or registry does not stop the service from starting.
func newPublisher(cfg *config.Config, lg *slog.Logger) (outbox.Publisher, error) {
	if !cfg.Kafka.Enabled() {
		lg.Info("KAFKA_BROKERS not set: outbox events are logged, not published")
		return outbox.LogPublisher{Logger: lg}, nil
	}
	schemaSet, err := schemas.Load()
	if err != nil {
		return nil, err
	}
	publisher, err := kafka.NewPublisher(kafka.Config{
		Brokers:           cfg.Kafka.Brokers,
		SchemaRegistryURL: cfg.Kafka.SchemaRegistryURL,
		Source:            "course-service",
		Schemas:           schemaSet,
	})
	if err != nil {
		return nil, err
	}
	lg.Info("outbox events are published to Kafka", "brokers", cfg.Kafka.Brokers, "schema_registry", cfg.Kafka.SchemaRegistryURL)
	return publisher, nil
}

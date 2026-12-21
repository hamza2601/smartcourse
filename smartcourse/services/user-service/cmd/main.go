package main

import (
	"context"
	"errors"
	"io"
	"log"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"

	apperrors "smartcourse/libs/common/errors"
	"smartcourse/libs/common/httpserver"
	"smartcourse/libs/common/kafka"
	"smartcourse/libs/common/logger"
	"smartcourse/libs/common/outbox"
	"smartcourse/services/user-service/config"
	"smartcourse/services/user-service/database"
	"smartcourse/services/user-service/domain"
	"smartcourse/services/user-service/persistence"
	"smartcourse/services/user-service/repositories"
	"smartcourse/services/user-service/routes"
	"smartcourse/services/user-service/schemas"
	"smartcourse/services/user-service/services"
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

	if err := seedAdmin(ctx, cfg, services.NewUserService(repositories.NewUserRepository(db.DB))); err != nil {
		return err
	}

	public, internal := routes.SetupUserServiceRoutes(db.DB, cfg)

	lg := logger.New("user-service")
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

	log.Printf("User Service: public API on :%s, internal API on :%s", cfg.Port, cfg.InternalPort)
	err = httpserver.Run(ctx,
		&http.Server{Addr: ":" + cfg.Port, Handler: public},
		&http.Server{Addr: ":" + cfg.InternalPort, Handler: internal},
	)
	// Stop the relay too when a server failed before any shutdown signal,
	// and let it finish its current batch before the DB is closed.
	stop()
	<-relayDone
	return err
}

// seedAdmin creates the first admin, since only admins can create users.
// It is a no-op unless ADMIN_EMAIL and ADMIN_PASSWORD are both set.
func seedAdmin(ctx context.Context, cfg *config.Config, userService *services.UserService) error {
	if cfg.AdminEmail == "" || cfg.AdminPassword == "" {
		return nil
	}
	_, err := userService.RegisterUser(ctx, "Admin", cfg.AdminEmail, domain.RoleAdmin, cfg.AdminPassword)
	var exists *apperrors.UserAlreadyExistsError
	if err != nil && !errors.As(err, &exists) {
		return err
	}
	log.Println("Admin user ready")
	return nil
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
		Source:            "user-service",
		Schemas:           schemaSet,
	})
	if err != nil {
		return nil, err
	}
	lg.Info("outbox events are published to Kafka", "brokers", cfg.Kafka.Brokers, "schema_registry", cfg.Kafka.SchemaRegistryURL)
	return publisher, nil
}

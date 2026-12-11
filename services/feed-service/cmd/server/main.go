// Command server runs feed-service: subscriptions, fan-out, and feed assembly.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"cloud.google.com/go/pubsub"

	"github.com/ahmedselimmansor-ctrl/video-platform/services/feed-service/internal/consumer"
	eventsPkg "github.com/ahmedselimmansor-ctrl/video-platform/services/feed-service/internal/events"
	"github.com/ahmedselimmansor-ctrl/video-platform/services/feed-service/internal/fanout"
	"github.com/ahmedselimmansor-ctrl/video-platform/services/feed-service/internal/rest"
	"github.com/ahmedselimmansor-ctrl/video-platform/services/feed-service/internal/rpc"
	"github.com/ahmedselimmansor-ctrl/video-platform/services/feed-service/internal/service"
	"github.com/ahmedselimmansor-ctrl/video-platform/services/feed-service/internal/store"
	"github.com/ahmedselimmansor-ctrl/video-platform/services/pkg/config"
	feedv1 "github.com/ahmedselimmansor-ctrl/video-platform/services/pkg/gen/videoplatform/feed/v1"
	"github.com/ahmedselimmansor-ctrl/video-platform/services/pkg/grpcx"
	"github.com/ahmedselimmansor-ctrl/video-platform/services/pkg/httpx"
	"github.com/ahmedselimmansor-ctrl/video-platform/services/pkg/log"
	"github.com/ahmedselimmansor-ctrl/video-platform/services/pkg/metrics"
)

func main() {
	if err := run(); err != nil {
		slog.Error("fatal", slog.String("error", err.Error()))
		os.Exit(1)
	}
}

func run() error {
	cfg, err := config.LoadBase("feed-service")
	if err != nil {
		return err
	}
	logger := log.Setup(cfg.ServiceName, cfg.Env, cfg.LogLevel, cfg.LogFormat)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	st, err := buildStore(ctx, cfg, logger)
	if err != nil {
		return err
	}
	defer func() {
		if err := st.Close(); err != nil {
			logger.Warn("closing store", slog.String("error", err.Error()))
		}
	}()

	threshold, err := config.Int64("FEED_FANOUT_THRESHOLD", fanout.DefaultThreshold)
	if err != nil {
		return err
	}
	concurrency, err := config.Int("FEED_FANOUT_CONCURRENCY", 8)
	if err != nil {
		return err
	}

	fanner := fanout.New(st, st, fanout.Options{Threshold: threshold, Concurrency: concurrency})

	// One Pub/Sub client serves both directions: feed-service consumes
	// video.published and produces user.subscribed.
	psClient, closePubSub, err := openPubSub(ctx, cfg, logger)
	if err != nil {
		return err
	}
	defer closePubSub()

	var events service.EventPublisher
	var stopEvents func()
	if psClient != nil {
		topic := config.String("TOPIC_USER_SUBSCRIBED", "user.subscribed")
		publisher := eventsPkg.New(psClient, topic)
		events, stopEvents = publisher, publisher.Stop
		logger.Info("publishing subscription events", slog.String("topic", topic))
	}
	if stopEvents != nil {
		// Flush before the client closes, or the last batch of notifications is
		// lost on every ordinary rollout.
		defer stopEvents()
	}

	// Ranker is left nil: the feed degrades to chronological until
	// recommendation-service is wired in, which is the same behaviour as the
	// circuit breaker being open.
	svc := service.New(st, fanner, service.Options{Events: events})

	grpcServer := grpcx.NewServer(logger)
	feedv1.RegisterFeedServiceServer(grpcServer, rpc.NewServer(svc))

	// HTTP is what the API gateway and recommendation-service call; gRPC is for
	// service-to-service. Both are adapters over the same service layer.
	// Publishes /metrics. The HPA scales on the request rate this
	// exports; without it the autoscaler falls back to its CPU
	// guardrail, which is the lagging signal the design avoids.
	registry := metrics.New(cfg.ServiceName)
	routes := rest.NewHandler(svc).Routes()

	httpServer := httpx.NewServer(httpx.Options{
		Port:    cfg.HTTPPort,
		Logger:  logger,
		Metrics: registry,
		Handler: httpx.Chain(
			routes,
			httpx.RequestID,
			httpx.Metrics(registry, routes),
			httpx.Recover,
			httpx.SecurityHeaders,
			httpx.Logger(logger),
			httpx.TrustedIdentity,
			httpx.Timeout(cfg.DefaultTimeout),
		),
		ReadinessChecks: []httpx.ReadinessCheck{{
			Name: "store",
			Check: func(ctx context.Context) error {
				_, err := st.CountSubscribers(ctx, "__readiness_probe__")
				return err
			},
		}},
	})

	// Fan-out is event-driven: video-service announces a video once it is
	// playable and this consumer materialises it into subscriber feeds. The
	// upload path must not block on writing to a million feeds, so nothing
	// here is on a request path.
	stopConsumer := startConsumer(ctx, psClient, svc, logger)
	defer stopConsumer()

	errCh := make(chan error, 3)
	go func() { errCh <- grpcx.Serve(grpcServer, cfg.GRPCPort, logger) }()
	go func() { errCh <- httpServer.Start() }()

	httpServer.SetReady(true)
	logger.Info("feed-service ready",
		slog.Int("http_port", cfg.HTTPPort),
		slog.Int("grpc_port", cfg.GRPCPort),
		slog.Int64("fanout_threshold", threshold))

	select {
	case err := <-errCh:
		if err != nil {
			return fmt.Errorf("server failed: %w", err)
		}
	case <-ctx.Done():
		logger.Info("shutdown signal received")
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), cfg.ShutdownGrace)
	defer cancel()

	if err := httpServer.Shutdown(shutdownCtx, 5*time.Second); err != nil {
		logger.Warn("http shutdown", slog.String("error", err.Error()))
	}

	stopped := make(chan struct{})
	go func() {
		grpcServer.GracefulStop()
		close(stopped)
	}()
	select {
	case <-stopped:
	case <-shutdownCtx.Done():
		grpcServer.Stop()
	}
	return nil
}

func buildStore(ctx context.Context, cfg config.Base, logger *slog.Logger) (store.Store, error) {
	instance := config.String("BIGTABLE_INSTANCE", "")
	if instance == "" || cfg.ProjectID == "" {
		if cfg.IsProd() {
			return nil, errors.New("BIGTABLE_INSTANCE and GCP_PROJECT_ID are required in production")
		}
		// The in-memory store loses everything on restart, which is fine on a
		// laptop and unacceptable anywhere else — hence the hard failure above.
		logger.Warn("bigtable not configured, using the in-memory store (development only)")
		return store.NewMemory(), nil
	}

	// The client picks up BIGTABLE_EMULATOR_HOST on its own, so `make dev`
	// exercises the same code path as production.
	if host := os.Getenv("BIGTABLE_EMULATOR_HOST"); host != "" {
		logger.Info("using bigtable emulator", slog.String("host", host))
	}

	connectCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	bt, err := store.NewBigtable(connectCtx, cfg.ProjectID, instance)
	if err != nil {
		return nil, err
	}
	logger.Info("connected to bigtable",
		slog.String("project", cfg.ProjectID), slog.String("instance", instance))
	return bt, nil
}

// openPubSub creates the shared client, when Pub/Sub is configured.
//
// A missing project disables messaging rather than failing startup. Reads and
// the HTTP fan-out endpoint still work, and a feed-service that refuses to
// serve because it cannot reach Pub/Sub would turn a messaging outage into a
// read outage.
func openPubSub(ctx context.Context, cfg config.Base, logger *slog.Logger) (*pubsub.Client, func(), error) {
	if cfg.ProjectID == "" {
		logger.Warn("messaging disabled", slog.String("reason", "GCP_PROJECT_ID not set"))
		return nil, func() {}, nil
	}

	client, err := pubsub.NewClient(ctx, cfg.ProjectID)
	if err != nil {
		return nil, nil, fmt.Errorf("create pubsub client: %w", err)
	}
	return client, func() {
		if err := client.Close(); err != nil {
			logger.Warn("closing pubsub client", slog.String("error", err.Error()))
		}
	}, nil
}

// startConsumer subscribes to video.published, when Pub/Sub is configured.
func startConsumer(ctx context.Context, client *pubsub.Client, svc *service.Service, logger *slog.Logger) func() {
	subID := config.String("SUB_VIDEO_PUBLISHED", "")
	if client == nil || subID == "" {
		logger.Warn("fan-out consumer disabled",
			slog.String("reason", "SUB_VIDEO_PUBLISHED not set or messaging disabled"))
		return func() {}
	}

	maxOutstanding, err := config.Int("PUBSUB_MAX_OUTSTANDING", 20)
	if err != nil {
		// A bad value should not take the service down; the default is a safe
		// bound and the misconfiguration is visible in the log.
		logger.Warn("invalid PUBSUB_MAX_OUTSTANDING, using the default",
			slog.String("error", err.Error()))
		maxOutstanding = 20
	}

	consumerCtx, cancel := context.WithCancel(ctx)
	c := consumer.New(client, subID, svc, logger, consumer.Options{MaxOutstanding: maxOutstanding})

	go func() {
		if err := c.Run(consumerCtx); err != nil && !errors.Is(err, context.Canceled) {
			logger.Error("fan-out consumer stopped", slog.String("error", err.Error()))
		}
	}()

	return cancel
}

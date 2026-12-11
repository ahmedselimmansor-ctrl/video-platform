// Command server runs engagement-service: views, reactions, watch progress and
// history.
//
// This is the hottest write path in the platform. Everything here is shaped
// around that: counters are atomic server-side increments, reactions are set
// membership rather than increments, and the read path is served from Bigtable
// with no joins.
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

	"github.com/jackc/pgx/v5/pgxpool"

	"cloud.google.com/go/pubsub"

	"github.com/ahmedselimmansor-ctrl/video-platform/services/engagement-service/internal/adapters"
	"github.com/ahmedselimmansor-ctrl/video-platform/services/engagement-service/internal/comments"
	"github.com/ahmedselimmansor-ctrl/video-platform/services/engagement-service/internal/rest"
	"github.com/ahmedselimmansor-ctrl/video-platform/services/engagement-service/internal/rpc"
	"github.com/ahmedselimmansor-ctrl/video-platform/services/engagement-service/internal/service"
	"github.com/ahmedselimmansor-ctrl/video-platform/services/engagement-service/internal/store"
	"github.com/ahmedselimmansor-ctrl/video-platform/services/pkg/config"
	engagementv1 "github.com/ahmedselimmansor-ctrl/video-platform/services/pkg/gen/videoplatform/engagement/v1"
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
	cfg, err := config.LoadBase("engagement-service")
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

	analytics, reactions, closePublishers, err := buildPublishers(ctx, cfg, logger)
	if err != nil {
		return err
	}
	defer closePublishers()

	svc := service.New(st, service.Options{Analytics: analytics, Reactions: reactions})

	commentRepo, closeComments, err := buildCommentRepository(ctx, cfg, logger)
	if err != nil {
		return err
	}
	defer closeComments()

	// The comment counter feeds the same store as views and likes, so the
	// watch page reads all four from one place.
	commentSvc := comments.NewService(commentRepo, comments.Options{Counters: svc})

	grpcServer := grpcx.NewServer(logger)
	engagementv1.RegisterEngagementServiceServer(grpcServer, rpc.NewServer(svc))

	// HTTP is the surface the API gateway calls; gRPC is for service-to-service.
	// Both are adapters over the same service layer, so they cannot drift.
	// Publishes /metrics. The HPA scales on the request rate this
	// exports; without it the autoscaler falls back to its CPU
	// guardrail, which is the lagging signal the design avoids.
	registry := metrics.New(cfg.ServiceName)
	routes := rest.NewHandler(svc, commentSvc).Routes()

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
				_, err := st.GetCounters(ctx, "__readiness_probe__")
				return err
			},
		}},
	})

	errCh := make(chan error, 2)
	go func() { errCh <- grpcx.Serve(grpcServer, cfg.GRPCPort, logger) }()
	go func() { errCh <- httpServer.Start() }()

	httpServer.SetReady(true)
	logger.Info("engagement-service ready",
		slog.Int("http_port", cfg.HTTPPort),
		slog.Int("grpc_port", cfg.GRPCPort))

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
		logger.Warn("grpc graceful stop timed out; forcing")
		grpcServer.Stop()
	}
	return nil
}

// buildAnalyticsPublisher connects the watch-beacon stream that feeds BigQuery.
//
// Returns a nil publisher when Pub/Sub is not configured, which the service
// treats as "record but do not report". That is the right default for local
// development and tests, and it is deliberately not an error even in
// production: reporting is downstream of everything the product serves, and a
// missing analytics topic should not stop the platform counting views.
func buildPublishers(ctx context.Context, cfg config.Base, logger *slog.Logger) (
	service.AnalyticsPublisher, service.ReactionPublisher, func(), error) {

	viewTopic := config.String("TOPIC_ENGAGEMENT_VIEW", "")
	reactionTopic := config.String("TOPIC_ENGAGEMENT_REACTION", "")

	if cfg.ProjectID == "" || (viewTopic == "" && reactionTopic == "") {
		logger.Warn("event publishing disabled",
			slog.String("reason", "GCP_PROJECT_ID or both topics unset"))
		// A typed nil in an interface is not a nil interface, so the concrete
		// nils have to be avoided rather than returned — otherwise the
		// service's `!= nil` guards pass and the first event panics.
		return nil, nil, func() {}, nil
	}

	client, err := pubsub.NewClient(ctx, cfg.ProjectID)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("create pubsub client: %w", err)
	}

	var analytics service.AnalyticsPublisher
	var reactions service.ReactionPublisher
	var stops []func()

	if viewTopic != "" {
		p := adapters.NewAnalyticsPublisher(client, viewTopic)
		analytics, stops = p, append(stops, p.Stop)
		logger.Info("analytics publishing enabled", slog.String("topic", viewTopic))
	}
	if reactionTopic != "" {
		p := adapters.NewReactionPublisher(client, reactionTopic)
		reactions, stops = p, append(stops, p.Stop)
		logger.Info("reaction publishing enabled", slog.String("topic", reactionTopic))
	}

	return analytics, reactions, func() {
		// Flush before the client closes, or the last batch is lost on every
		// ordinary rollout.
		for _, stop := range stops {
			stop()
		}
		if err := client.Close(); err != nil {
			logger.Warn("closing pubsub client", slog.String("error", err.Error()))
		}
	}, nil
}

// buildCommentRepository connects the comment store.
//
// Comments are relational and read-your-writes matters — a user who posts and
// does not immediately see their comment posts it again — so they live in
// Postgres rather than alongside the counters in Bigtable.
func buildCommentRepository(ctx context.Context, cfg config.Base, logger *slog.Logger) (comments.Repository, func(), error) {
	if cfg.DatabaseURL == "" {
		if cfg.IsProd() {
			return nil, nil, errors.New("DATABASE_URL is required in production for comments")
		}
		logger.Warn("DATABASE_URL not set, comments use the in-memory repository (development only)")
		return comments.NewMemory(), func() {}, nil
	}

	poolCfg, err := pgxpool.ParseConfig(cfg.DatabaseURL)
	if err != nil {
		return nil, nil, fmt.Errorf("parse DATABASE_URL: %w", err)
	}
	poolCfg.MaxConns = 20
	poolCfg.MaxConnLifetime = 30 * time.Minute

	connectCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	pool, err := pgxpool.NewWithConfig(connectCtx, poolCfg)
	if err != nil {
		return nil, nil, fmt.Errorf("connect to postgres: %w", err)
	}
	if err := pool.Ping(connectCtx); err != nil {
		pool.Close()
		return nil, nil, fmt.Errorf("ping postgres: %w", err)
	}

	logger.Info("connected to postgres for comments")
	return comments.NewPostgres(pool), pool.Close, nil
}

func buildStore(ctx context.Context, cfg config.Base, logger *slog.Logger) (store.Store, error) {
	instance := config.String("BIGTABLE_INSTANCE", "")
	if instance == "" || cfg.ProjectID == "" {
		if cfg.IsProd() {
			return nil, errors.New("BIGTABLE_INSTANCE and GCP_PROJECT_ID are required in production")
		}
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

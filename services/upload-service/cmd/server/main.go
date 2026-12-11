// Command server runs upload-service: it mints resumable GCS upload sessions,
// tracks their progress, and enforces per-user quotas and size limits.
//
// Video bytes never pass through this process — it hands the client a signed
// session URI and gets out of the way.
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
	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"

	"github.com/ahmedselimmansor-ctrl/video-platform/services/pkg/config"
	uploadv1 "github.com/ahmedselimmansor-ctrl/video-platform/services/pkg/gen/videoplatform/upload/v1"
	"github.com/ahmedselimmansor-ctrl/video-platform/services/pkg/grpcx"
	"github.com/ahmedselimmansor-ctrl/video-platform/services/pkg/httpx"
	"github.com/ahmedselimmansor-ctrl/video-platform/services/pkg/log"
	"github.com/ahmedselimmansor-ctrl/video-platform/services/pkg/metrics"
	"github.com/ahmedselimmansor-ctrl/video-platform/services/upload-service/internal/repo"
	"github.com/ahmedselimmansor-ctrl/video-platform/services/upload-service/internal/rest"
	"github.com/ahmedselimmansor-ctrl/video-platform/services/upload-service/internal/rpc"
	"github.com/ahmedselimmansor-ctrl/video-platform/services/upload-service/internal/service"
	"github.com/ahmedselimmansor-ctrl/video-platform/services/upload-service/internal/storage"
)

func main() {
	if err := run(); err != nil {
		slog.Error("fatal", slog.String("error", err.Error()))
		os.Exit(1)
	}
}

func run() error {
	cfg, err := config.LoadBase("upload-service")
	if err != nil {
		return err
	}
	logger := log.Setup(cfg.ServiceName, cfg.Env, cfg.LogLevel, cfg.LogFormat)

	// Signals first: a slow dependency during startup should still be
	// interruptible rather than requiring a SIGKILL.
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	repository, closeRepo, err := buildRepository(ctx, cfg, logger)
	if err != nil {
		return err
	}
	defer closeRepo()

	backend, err := buildStorage(ctx, cfg, logger)
	if err != nil {
		return err
	}

	quotas := service.Quotas{
		PerHour: mustInt("UPLOAD_QUOTA_PER_HOUR", service.DefaultQuotas.PerHour),
		PerDay:  mustInt("UPLOAD_QUOTA_PER_DAY", service.DefaultQuotas.PerDay),
	}
	svc := service.New(repository, backend, service.Options{Quotas: quotas})

	// gRPC: the production interface, called by the gateway.
	grpcServer := grpcx.NewServer(logger)
	uploadv1.RegisterUploadServiceServer(grpcServer, rpc.NewServer(svc))

	// HTTP: health, plus the same API for local development and tooling.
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
		ReadinessChecks: readinessChecks(repository),
	})

	errCh := make(chan error, 2)
	go func() { errCh <- grpcx.Serve(grpcServer, cfg.GRPCPort, logger) }()
	go func() { errCh <- httpServer.Start() }()

	go reapLoop(ctx, svc, logger)

	httpServer.SetReady(true)
	logger.Info("upload-service ready",
		slog.Int("http_port", cfg.HTTPPort),
		slog.Int("grpc_port", cfg.GRPCPort),
		slog.String("env", cfg.Env))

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

	// Drain HTTP first (it flips readiness so the LB stops sending traffic),
	// then stop gRPC gracefully so in-flight RPCs finish.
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

	logger.Info("shutdown complete")
	return nil
}

func buildRepository(ctx context.Context, cfg config.Base, logger *slog.Logger) (repo.Repository, func(), error) {
	if cfg.DatabaseURL == "" {
		if cfg.IsProd() {
			return nil, nil, errors.New("DATABASE_URL is required in production")
		}
		logger.Warn("DATABASE_URL not set, using the in-memory repository (development only)")
		return repo.NewMemory(), func() {}, nil
	}

	poolCfg, err := pgxpool.ParseConfig(cfg.DatabaseURL)
	if err != nil {
		return nil, nil, fmt.Errorf("parse DATABASE_URL: %w", err)
	}
	// A bounded pool is backpressure: exceeding it fails fast instead of
	// queueing until the request deadline expires.
	poolCfg.MaxConns = int32(mustInt("DB_MAX_CONNS", 20))
	poolCfg.MinConns = int32(mustInt("DB_MIN_CONNS", 2))
	poolCfg.MaxConnLifetime = 30 * time.Minute
	poolCfg.MaxConnIdleTime = 5 * time.Minute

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
	logger.Info("connected to postgres", slog.Int("max_conns", int(poolCfg.MaxConns)))
	return repo.NewPostgres(pool), pool.Close, nil
}

func buildStorage(ctx context.Context, cfg config.Base, logger *slog.Logger) (storage.Backend, error) {
	bucket := config.String("UPLOAD_BUCKET", "")
	if bucket == "" {
		if cfg.IsProd() {
			return nil, errors.New("UPLOAD_BUCKET is required in production")
		}
		logger.Warn("UPLOAD_BUCKET not set, using the in-memory storage backend (development only)")
		return storage.NewMemory(), nil
	}

	var opts []func(*storage.GCS)
	if base := config.String("STORAGE_BASE_URL", ""); base != "" {
		// Points at the fake-gcs-server in docker-compose.
		opts = append(opts, storage.WithBaseURL(base))
	}

	var tokens storage.TokenSource
	if config.Bool("STORAGE_ANONYMOUS", false) {
		logger.Warn("storage credentials disabled (development only)")
	} else {
		// Workload Identity supplies these; no service-account key file exists
		// anywhere in the image or the repo.
		creds, err := google.FindDefaultCredentials(ctx,
			"https://www.googleapis.com/auth/devstorage.read_write")
		if err != nil {
			return nil, fmt.Errorf("find default google credentials: %w", err)
		}
		tokens = &oauthTokens{src: creds.TokenSource}
	}

	logger.Info("using GCS storage backend", slog.String("bucket", bucket))
	return storage.NewGCS(bucket, tokens, opts...), nil
}

type oauthTokens struct{ src oauth2.TokenSource }

func (t *oauthTokens) Token(context.Context) (string, error) {
	tok, err := t.src.Token()
	if err != nil {
		return "", err
	}
	return tok.AccessToken, nil
}

func readinessChecks(r repo.Repository) []httpx.ReadinessCheck {
	pg, ok := r.(*repo.Postgres)
	if !ok {
		return nil
	}
	return []httpx.ReadinessCheck{{
		Name: "postgres",
		Check: func(ctx context.Context) error {
			_, err := pg.CountRecentUploads(ctx, "__readiness_probe__", time.Now())
			return err
		},
	}}
}

// reapLoop deletes staging objects for sessions that were never finished. It is
// safe to run in every replica: deletes are idempotent and the status update is
// a no-op when repeated.
func reapLoop(ctx context.Context, svc *service.Service, logger *slog.Logger) {
	interval := config.Duration("REAPER_INTERVAL", 5*time.Minute)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			runCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
			n, err := svc.ReapExpired(runCtx, 100)
			cancel()
			if err != nil {
				logger.Warn("reaper failed", slog.String("error", err.Error()))
				continue
			}
			if n > 0 {
				logger.Info("reaped expired upload sessions", slog.Int("count", n))
			}
		}
	}
}

func mustInt(key string, def int) int {
	v, err := config.Int(key, def)
	if err != nil {
		slog.Warn("invalid integer config, using default",
			slog.String("key", key), slog.Int("default", def))
		return def
	}
	return v
}

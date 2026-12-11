// Command server runs transcode-service: it consumes `video.uploaded`, submits
// jobs to the Transcoder API, and publishes lifecycle events.
//
// This is a Pub/Sub consumer, not a request/response service. Its scaling
// signal is subscription backlog rather than CPU, and its concurrency is
// bounded so that saturation shows up as a growing backlog rather than an
// OOM-killed pod.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"cloud.google.com/go/pubsub"
	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/oauth2/google"

	"github.com/ahmedselimmansor-ctrl/video-platform/services/pkg/config"
	"github.com/ahmedselimmansor-ctrl/video-platform/services/pkg/httpx"
	"github.com/ahmedselimmansor-ctrl/video-platform/services/pkg/log"
	"github.com/ahmedselimmansor-ctrl/video-platform/services/pkg/metrics"
	"github.com/ahmedselimmansor-ctrl/video-platform/services/transcode-service/internal/adapters"
	"github.com/ahmedselimmansor-ctrl/video-platform/services/transcode-service/internal/pipeline"
)

func main() {
	if err := run(); err != nil {
		slog.Error("fatal", slog.String("error", err.Error()))
		os.Exit(1)
	}
}

func run() error {
	cfg, err := config.LoadBase("transcode-service")
	if err != nil {
		return err
	}
	logger := log.Setup(cfg.ServiceName, cfg.Env, cfg.LogLevel, cfg.LogFormat)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	if cfg.ProjectID == "" {
		return errors.New("GCP_PROJECT_ID is required")
	}
	if cfg.DatabaseURL == "" {
		return errors.New("DATABASE_URL is required")
	}

	pool, err := openPostgres(ctx, cfg.DatabaseURL)
	if err != nil {
		return err
	}
	defer pool.Close()

	psClient, err := pubsub.NewClient(ctx, cfg.ProjectID)
	if err != nil {
		return fmt.Errorf("create pubsub client: %w", err)
	}
	defer psClient.Close()

	creds, err := google.FindDefaultCredentials(ctx, "https://www.googleapis.com/auth/cloud-platform")
	if err != nil {
		return fmt.Errorf("find default credentials: %w", err)
	}

	publisher := adapters.NewPubSubPublisher(psClient, config.String("TOPIC_VIDEO_STATUS", "video.transcoded"))
	defer publisher.Stop()

	handler := pipeline.NewHandler(
		adapters.NewGCPTranscoder(
			cfg.ProjectID,
			config.String("TRANSCODER_LOCATION", cfg.Region),
			config.String("TOPIC_TRANSCODER_EVENTS", "transcoder.events"),
			creds.TokenSource,
		),
		adapters.NewFFProbe(),
		adapters.NewPostgresStore(pool),
		adapters.NewPostgresSessionVerifier(pool),
		publisher,
		pipeline.Options{OutputRoot: config.String("MEDIA_BUCKET_URI", "gs://video-platform-media")},
	)

	// No request metrics — this service serves no routes; it pulls its own
	// work and scales on Pub/Sub backlog. The Go runtime and process series
	// still matter though: for a consumer, "is it GC-thrashing or out of file
	// descriptors" is the first question during an incident. It also stops
	// PodMonitoring scraping a 404 on every interval.
	registry := metrics.New(cfg.ServiceName)

	httpServer := httpx.NewServer(httpx.Options{
		Port:    cfg.HTTPPort,
		Logger:  logger,
		Metrics: registry,
		ReadinessChecks: []httpx.ReadinessCheck{{
			Name:  "postgres",
			Check: func(ctx context.Context) error { return pool.Ping(ctx) },
		}},
	})

	errCh := make(chan error, 3)
	go func() { errCh <- httpServer.Start() }()

	go func() {
		errCh <- consume(ctx, psClient,
			config.String("SUB_VIDEO_UPLOADED", "video-uploaded-sub"), logger,
			func(ctx context.Context, data []byte) error {
				var ev pipeline.UploadedEvent
				if err := json.Unmarshal(data, &ev); err != nil {
					// Unparseable payloads can never succeed on retry; ack so
					// they go to the DLQ via the poison-message path instead of
					// looping.
					logger.Error("malformed video.uploaded payload", slog.String("error", err.Error()))
					return nil
				}
				return handler.Handle(ctx, ev)
			})
	}()

	go func() {
		errCh <- consume(ctx, psClient,
			config.String("SUB_TRANSCODER_EVENTS", "transcoder-events-sub"), logger,
			func(ctx context.Context, data []byte) error {
				var ev pipeline.CompletedEvent
				if err := json.Unmarshal(data, &ev); err != nil {
					logger.Error("malformed transcoder completion payload", slog.String("error", err.Error()))
					return nil
				}
				return handler.HandleCompletion(ctx, ev)
			})
	}()

	httpServer.SetReady(true)
	logger.Info("transcode-service ready", slog.Int("http_port", cfg.HTTPPort))

	select {
	case err := <-errCh:
		if err != nil && !errors.Is(err, context.Canceled) {
			return err
		}
	case <-ctx.Done():
		logger.Info("shutdown signal received")
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), cfg.ShutdownGrace)
	defer cancel()
	return httpServer.Shutdown(shutdownCtx, 5*time.Second)
}

// consume runs a Pub/Sub subscription with bounded in-flight work.
//
// The outstanding-message and byte limits are the backpressure mechanism: when
// a pod is saturated it stops leasing, the subscription backlog grows, and the
// HPA scales on that backlog. Without the bound, a pod accepts everything,
// buffers it in memory, and converts a throughput problem into an OOM-kill —
// which loses the buffer and turns a slowdown into data loss.
func consume(ctx context.Context, client *pubsub.Client, subID string, logger *slog.Logger,
	handle func(context.Context, []byte) error) error {

	sub := client.Subscription(subID)
	sub.ReceiveSettings = pubsub.ReceiveSettings{
		MaxOutstandingMessages: mustInt("PUBSUB_MAX_OUTSTANDING", 50),
		MaxOutstandingBytes:    int(mustInt("PUBSUB_MAX_OUTSTANDING_BYTES", 64<<20)),
		NumGoroutines:          mustInt("PUBSUB_GOROUTINES", 4),
		// Transcode submission is quick, but ffprobe against a large object is
		// not. The library extends the ack deadline automatically up to this.
		MaxExtension: 10 * time.Minute,
	}

	logger.Info("consuming subscription",
		slog.String("subscription", subID),
		slog.Int("max_outstanding", sub.ReceiveSettings.MaxOutstandingMessages))

	return sub.Receive(ctx, func(ctx context.Context, msg *pubsub.Message) {
		l := logger.With(slog.String("message_id", msg.ID), slog.String("subscription", subID))
		start := time.Now()

		if err := handle(log.WithContext(ctx, l), msg.Data); err != nil {
			// Nack so Pub/Sub retries with backoff and eventually dead-letters.
			l.Error("message handling failed, nacking",
				slog.String("error", err.Error()),
				slog.Duration("duration", time.Since(start)))
			msg.Nack()
			return
		}
		msg.Ack()
		l.Debug("message handled", slog.Duration("duration", time.Since(start)))
	})
}

func openPostgres(ctx context.Context, url string) (*pgxpool.Pool, error) {
	poolCfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		return nil, fmt.Errorf("parse DATABASE_URL: %w", err)
	}
	poolCfg.MaxConns = int32(mustInt("DB_MAX_CONNS", 10))
	poolCfg.MaxConnLifetime = 30 * time.Minute

	connectCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	pool, err := pgxpool.NewWithConfig(connectCtx, poolCfg)
	if err != nil {
		return nil, fmt.Errorf("connect to postgres: %w", err)
	}
	if err := pool.Ping(connectCtx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("ping postgres: %w", err)
	}
	return pool, nil
}

func mustInt(key string, def int) int {
	v, err := config.Int(key, def)
	if err != nil {
		return def
	}
	return v
}

// Package consumer subscribes feed-service to video lifecycle events.
//
// Fan-out is triggered by an event, not by an API call. The upload path must
// not block on writing to a million subscriber feeds, and a creator with a
// large audience would otherwise turn one HTTP request into a multi-second
// write amplification the uploader waits through.
package consumer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"cloud.google.com/go/pubsub"

	"github.com/ahmedselimmansor-ctrl/video-platform/services/feed-service/internal/fanout"
	"github.com/ahmedselimmansor-ctrl/video-platform/services/pkg/log"
)

// Fanner is the subset of the service layer this consumer needs.
type Fanner interface {
	FanOut(ctx context.Context, channelID string, item fanout.Item) (fanout.Result, error)
}

// PublishedEvent is the `video.published` payload, emitted by video-service
// once a video is playable. Field names match what it sends.
type PublishedEvent struct {
	VideoID      string `json:"video_id"`
	OwnerID      string `json:"owner_id"`
	Title        string `json:"title"`
	ThumbnailURL string `json:"thumbnail_url"`
	DurationMS   int64  `json:"duration_ms"`
	Visibility   string `json:"visibility"`
	PublishedAt  string `json:"published_at"`
}

type Consumer struct {
	sub    *pubsub.Subscription
	svc    Fanner
	logger *slog.Logger
}

type Options struct {
	// MaxOutstanding bounds in-flight work. This is the backpressure
	// mechanism: a saturated pod stops leasing, the backlog grows, and the
	// autoscaler reads that backlog. Unbounded, a pod accepts everything,
	// buffers it, and gets OOM-killed — which loses the buffer and turns a
	// slowdown into dropped fan-outs.
	MaxOutstanding int
	NumGoroutines  int
}

func New(client *pubsub.Client, subscriptionID string, svc Fanner, logger *slog.Logger, opts Options) *Consumer {
	if opts.MaxOutstanding <= 0 {
		// Deliberately low. One message can mean hundreds of thousands of
		// subscriber writes, so the useful concurrency limit is far below what
		// a request-shaped workload would want.
		opts.MaxOutstanding = 20
	}
	if opts.NumGoroutines <= 0 {
		opts.NumGoroutines = 2
	}

	sub := client.Subscription(subscriptionID)
	sub.ReceiveSettings = pubsub.ReceiveSettings{
		MaxOutstandingMessages: opts.MaxOutstanding,
		MaxOutstandingBytes:    32 << 20,
		NumGoroutines:          opts.NumGoroutines,
		// A large fan-out is slow by nature. Without room to extend the ack
		// deadline, Pub/Sub redelivers mid-write and a second worker starts the
		// same fan-out alongside the first.
		MaxExtension: 10 * time.Minute,
	}

	return &Consumer{sub: sub, svc: svc, logger: logger}
}

// Run consumes until the context is cancelled.
func (c *Consumer) Run(ctx context.Context) error {
	c.logger.Info("consuming published videos",
		slog.String("subscription", c.sub.String()),
		slog.Int("max_outstanding", c.sub.ReceiveSettings.MaxOutstandingMessages))

	return c.sub.Receive(ctx, func(ctx context.Context, msg *pubsub.Message) {
		logger := c.logger.With(slog.String("message_id", msg.ID))
		start := time.Now()

		var ev PublishedEvent
		if err := json.Unmarshal(msg.Data, &ev); err != nil {
			// Unparseable payloads cannot succeed on retry. Ack so they reach
			// the DLQ through the delivery-attempt path instead of looping.
			logger.Error("malformed video.published payload", slog.String("error", err.Error()))
			msg.Ack()
			return
		}

		if err := c.handle(log.WithContext(ctx, logger), ev); err != nil {
			if errors.Is(err, errUnprocessable) {
				logger.Error("dropping unprocessable event", slog.String("error", err.Error()))
				msg.Ack()
				return
			}
			// A partial fan-out is safe to retry: writes are keyed by
			// (subscriber, video) and applying one twice is a no-op, so a
			// redelivery resumes rather than duplicating.
			logger.Error("fan-out failed, nacking",
				slog.String("error", err.Error()),
				slog.String("video_id", ev.VideoID),
				slog.Duration("duration", time.Since(start)))
			msg.Nack()
			return
		}

		msg.Ack()
		logger.Debug("fanned out", slog.String("video_id", ev.VideoID),
			slog.Duration("duration", time.Since(start)))
	})
}

var errUnprocessable = errors.New("unprocessable event")

func (c *Consumer) handle(ctx context.Context, ev PublishedEvent) error {
	if ev.VideoID == "" || ev.OwnerID == "" {
		return fmt.Errorf("%w: video_id and owner_id are required", errUnprocessable)
	}

	item := fanout.Item{
		VideoID:      ev.VideoID,
		OwnerID:      ev.OwnerID,
		Title:        ev.Title,
		ThumbnailURL: ev.ThumbnailURL,
		DurationMS:   ev.DurationMS,
		Reason:       "subscription",
		PublishedAt:  time.Now().UTC(),
	}
	// The publisher's timestamp, when it parses. Falling back to now() rather
	// than rejecting keeps a clock problem upstream from blocking the fan-out,
	// at the cost of ordering the item slightly late in the feed.
	if ev.PublishedAt != "" {
		if at, err := time.Parse(time.RFC3339, ev.PublishedAt); err == nil {
			item.PublishedAt = at
		}
	}

	result, err := c.svc.FanOut(ctx, ev.OwnerID, item)
	if err != nil {
		return err
	}

	log.FromContext(ctx).Info("fan-out complete",
		slog.String("video_id", ev.VideoID),
		slog.Int64("subscribers_written", result.SubscribersWritten),
		slog.Bool("used_read_fanout", result.UsedReadFanout))
	return nil
}

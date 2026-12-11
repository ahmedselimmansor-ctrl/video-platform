// Package adapters holds the outbound integrations engagement-service needs
// that are not its primary datastore.
package adapters

import (
	"context"
	"encoding/json"
	"log/slog"
	"sync/atomic"
	"time"

	"cloud.google.com/go/pubsub"

	"github.com/ahmedselimmansor-ctrl/video-platform/services/engagement-service/internal/domain"
	"github.com/ahmedselimmansor-ctrl/video-platform/services/pkg/log"
)

// AnalyticsPublisher emits watch beacons onto the analytics stream.
//
// Publishing is asynchronous by design. The beacon endpoint answers 202 and the
// client moves on; making it wait for a Pub/Sub round trip would add a network
// hop to the hottest write path on the platform in exchange for durability
// that the reporting pipeline does not need. Failures are counted and logged
// rather than returned, because the alternative — failing the beacon — would
// let a degraded analytics pipeline take down playback telemetry for every
// client at once.
type AnalyticsPublisher struct {
	topic *pubsub.Topic

	published atomic.Int64
	failed    atomic.Int64
}

func NewAnalyticsPublisher(client *pubsub.Client, topicID string) *AnalyticsPublisher {
	topic := client.Topic(topicID)

	// No message ordering here, unlike the video lifecycle topic. Watch
	// beacons are independent samples that the pipeline groups into windows by
	// their own event time, so ordering would cost throughput — an ordering key
	// serialises publishes that share it — and buy nothing.
	topic.PublishSettings.DelayThreshold = 100 * time.Millisecond
	topic.PublishSettings.CountThreshold = 100

	// Bound the client-side buffer. Without this, a Pub/Sub outage means the
	// buffer grows until the pod is OOM-killed, which takes the counter writes
	// down with it — converting a degraded reporting pipeline into an
	// engagement outage.
	topic.PublishSettings.FlowControlSettings = pubsub.FlowControlSettings{
		MaxOutstandingMessages: 10_000,
		MaxOutstandingBytes:    64 << 20,
		LimitExceededBehavior:  pubsub.FlowControlSignalError,
	}

	return &AnalyticsPublisher{topic: topic}
}

// Stop flushes anything still buffered. Called during shutdown, before the
// grace period expires, so an ordinary rollout does not drop the last batch.
func (p *AnalyticsPublisher) Stop() { p.topic.Stop() }

// Stats reports cumulative publish outcomes, for the /metrics endpoint.
func (p *AnalyticsPublisher) Stats() (published, failed int64) {
	return p.published.Load(), p.failed.Load()
}

func (p *AnalyticsPublisher) PublishView(ctx context.Context, ev domain.ViewEvent) {
	// Field names match the BigQuery schema in
	// infra/terraform/modules/bigquery so the Dataflow job is a passthrough
	// rather than a mapping layer that has to be kept in step with both ends.
	// Field names and units match the BigQuery schema in
	// infra/terraform/modules/bigquery exactly, so the Dataflow job is a
	// passthrough rather than a mapping layer that has to be kept in step with
	// both ends. Milliseconds all the way through — the wire format, the topic
	// and the warehouse share one vocabulary, and no stage has to remember
	// which side of it converts.
	payload := map[string]any{
		"event_id":     ev.EventID,
		"event_time":   ev.OccurredAt.UTC().Format(time.RFC3339Nano),
		"video_id":     ev.VideoID,
		"session_id":   ev.SessionID,
		"watch_ms":     ev.WatchMS,
		"position_ms":  ev.PositionMS,
		"rendition":    ev.Rendition,
		"buffering_ms": ev.BufferingMS,
		"device_type":  ev.DeviceType,
		"country":      ev.Country,
		"referrer":     ev.Referrer,
	}
	// Omitted rather than sent empty when the viewer is signed out. The column
	// is nullable, and "" would make every anonymous session look like one
	// shared user in any query that groups by it.
	if ev.UserID != "" {
		payload["user_id"] = ev.UserID
	}
	// Join time is only meaningful on the beacon that carries it. Sending 0 on
	// every subsequent beacon would drag any average over the session count
	// towards zero and make startup look faster than it is.
	if ev.StartupMS > 0 {
		payload["startup_ms"] = ev.StartupMS
	}

	data, err := json.Marshal(payload)
	if err != nil {
		p.failed.Add(1)
		log.FromContext(ctx).Error("marshal watch event", slog.String("error", err.Error()))
		return
	}

	logger := log.FromContext(ctx)
	result := p.topic.Publish(ctx, &pubsub.Message{
		Data: data,
		// Lets the pipeline drop redeliveries without parsing the body.
		Attributes: map[string]string{"event_id": ev.EventID},
	})

	// The caller's context is cancelled when its request ends, which is long
	// before the batch flushes, so the result is awaited on a background
	// context. The goroutine is bounded by the flow-control settings above.
	go func() {
		if _, err := result.Get(context.WithoutCancel(ctx)); err != nil {
			p.failed.Add(1)
			logger.Warn("publish watch event",
				slog.String("error", err.Error()),
				slog.String("event_id", ev.EventID))
			return
		}
		p.published.Add(1)
	}()
}

// ReactionPublisher announces likes and dislikes so creators can be notified.
//
// A separate topic from the watch stream: reactions are low-volume, ordered per
// video, and retained for a week, while beacons are the highest-volume topic on
// the platform and retained for a day. Sharing one topic would force the
// stricter of every setting onto both.
type ReactionPublisher struct {
	topic *pubsub.Topic

	published atomic.Int64
	failed    atomic.Int64
}

func NewReactionPublisher(client *pubsub.Client, topicID string) *ReactionPublisher {
	topic := client.Topic(topicID)
	// Ordered per video, so a like immediately followed by its withdrawal
	// cannot be observed in the wrong order and leave a phantom notification.
	topic.EnableMessageOrdering = true
	topic.PublishSettings.DelayThreshold = 100 * time.Millisecond
	topic.PublishSettings.FlowControlSettings = pubsub.FlowControlSettings{
		MaxOutstandingMessages: 5_000,
		MaxOutstandingBytes:    32 << 20,
		LimitExceededBehavior:  pubsub.FlowControlSignalError,
	}
	return &ReactionPublisher{topic: topic}
}

func (p *ReactionPublisher) Stop() { p.topic.Stop() }

func (p *ReactionPublisher) Stats() (published, failed int64) {
	return p.published.Load(), p.failed.Load()
}

func (p *ReactionPublisher) PublishReaction(ctx context.Context, userID, videoID string, current, previous domain.Reaction) {
	payload := map[string]any{
		"video_id":    videoID,
		"user_id":     userID,
		"reaction":    string(current),
		"previous":    string(previous),
		"occurred_at": time.Now().UTC().Format(time.RFC3339Nano),
	}

	data, err := json.Marshal(payload)
	if err != nil {
		p.failed.Add(1)
		log.FromContext(ctx).Error("marshal reaction event", slog.String("error", err.Error()))
		return
	}

	logger := log.FromContext(ctx)
	result := p.topic.Publish(ctx, &pubsub.Message{
		Data:        data,
		OrderingKey: videoID,
		Attributes: map[string]string{
			"video_id": videoID,
			// Lets a consumer select only the reactions worth notifying about
			// server-side — a withdrawal is not a notification.
			"reaction": string(current),
		},
	})

	go func() {
		if _, err := result.Get(context.WithoutCancel(ctx)); err != nil {
			p.failed.Add(1)
			logger.Warn("publish reaction event",
				slog.String("error", err.Error()),
				slog.String("video_id", videoID))
			return
		}
		p.published.Add(1)
	}()
}

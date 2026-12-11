// Package events publishes the subscription-graph changes other services react
// to.
package events

import (
	"context"
	"encoding/json"
	"log/slog"
	"sync/atomic"
	"time"

	"cloud.google.com/go/pubsub"

	"github.com/ahmedselimmansor-ctrl/video-platform/services/pkg/log"
)

// Publisher emits `user.subscribed`.
//
// notification-service has consumed this topic since it was written; nothing
// ever produced it, so "X subscribed to your channel" was a feature that could
// not fire. Publishing is asynchronous: subscribing is a user-facing write and
// must not wait on, or fail because of, a notification fan-out.
type Publisher struct {
	topic *pubsub.Topic

	published atomic.Int64
	failed    atomic.Int64
}

func New(client *pubsub.Client, topicID string) *Publisher {
	topic := client.Topic(topicID)
	// Ordered by channel, so a subscribe followed quickly by an unsubscribe
	// cannot be observed in the wrong order and leave a phantom notification.
	topic.EnableMessageOrdering = true
	topic.PublishSettings.DelayThreshold = 100 * time.Millisecond

	// Bound the client-side buffer: without it a Pub/Sub outage grows the
	// buffer until the pod is OOM-killed, taking the subscription writes with
	// it and turning a notification problem into a feed outage.
	topic.PublishSettings.FlowControlSettings = pubsub.FlowControlSettings{
		MaxOutstandingMessages: 5_000,
		MaxOutstandingBytes:    32 << 20,
		LimitExceededBehavior:  pubsub.FlowControlSignalError,
	}

	return &Publisher{topic: topic}
}

// Stop flushes anything buffered, so an ordinary rollout does not drop the last
// batch of notifications.
func (p *Publisher) Stop() { p.topic.Stop() }

// Stats reports cumulative publish outcomes.
func (p *Publisher) Stats() (published, failed int64) {
	return p.published.Load(), p.failed.Load()
}

// PublishSubscribed announces a new subscriber.
//
// Field names match what notification-service reads.
func (p *Publisher) PublishSubscribed(ctx context.Context, subscriberID, channelID, notify string) {
	payload := map[string]any{
		"subscriber_id": subscriberID,
		"channel_id":    channelID,
		"notify":        notify,
		"subscribed_at": time.Now().UTC().Format(time.RFC3339Nano),
	}

	data, err := json.Marshal(payload)
	if err != nil {
		p.failed.Add(1)
		log.FromContext(ctx).Error("marshal subscription event", slog.String("error", err.Error()))
		return
	}

	logger := log.FromContext(ctx)
	result := p.topic.Publish(ctx, &pubsub.Message{
		Data:        data,
		OrderingKey: channelID,
		Attributes: map[string]string{
			"channel_id": channelID,
			// Lets a subscriber select only the subscriptions that asked to be
			// notified, server-side, instead of receiving every one.
			"notify": notify,
		},
	})

	// The caller's request context is cancelled long before the batch flushes,
	// so the result is awaited on a detached context.
	go func() {
		if _, err := result.Get(context.WithoutCancel(ctx)); err != nil {
			p.failed.Add(1)
			logger.Warn("publish subscription event",
				slog.String("error", err.Error()),
				slog.String("channel_id", channelID))
			return
		}
		p.published.Add(1)
	}()
}

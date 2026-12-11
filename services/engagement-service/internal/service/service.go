// Package service holds the engagement business rules: what counts as a view,
// how a reaction changes the counters, and how watch progress is recorded.
package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/ahmedselimmansor-ctrl/video-platform/services/engagement-service/internal/domain"
	"github.com/ahmedselimmansor-ctrl/video-platform/services/engagement-service/internal/store"
	"github.com/ahmedselimmansor-ctrl/video-platform/services/pkg/log"
)

// DedupWindow bounds how long an event ID is remembered. It has to exceed the
// Pub/Sub retry horizon (5 attempts with exponential backoff) or a late
// redelivery slips through and double-counts.
const DedupWindow = 10 * time.Minute

// AnalyticsPublisher emits watch beacons onto the analytics stream, where a
// Dataflow job windows them and writes them to BigQuery.
//
// It is a separate port from the store on purpose. The store holds the numbers
// the product reads back — view counts, watch progress — and a failure there
// has to fail the request. This is the reporting path: losing a sample costs a
// row in a dashboard, and refusing the beacon over it would mean a degraded
// analytics pipeline could take down playback telemetry for every client.
type AnalyticsPublisher interface {
	// PublishView must not block on network I/O. Implementations are expected
	// to hand off to a batching client and report failures out of band.
	PublishView(ctx context.Context, ev domain.ViewEvent)
}

// ReactionPublisher announces reactions so creators can be notified.
//
// Distinct from AnalyticsPublisher: that one feeds a warehouse and losing a
// sample costs a dashboard row, while this drives a user-visible notification.
// They share a Pub/Sub client but not a topic, a consumer, or a retention
// policy, so collapsing them into one port would only obscure that.
type ReactionPublisher interface {
	// PublishReaction must not block on network I/O.
	PublishReaction(ctx context.Context, userID, videoID string, current, previous domain.Reaction)
}

type Service struct {
	store     store.Store
	analytics AnalyticsPublisher
	reactions ReactionPublisher
	now       func() time.Time
}

type Options struct {
	Now func() time.Time

	// Analytics is optional. Left nil — in tests, and in local development
	// where there is no Pub/Sub — beacons are recorded and simply not
	// reported, rather than the service refusing to start.
	Analytics AnalyticsPublisher

	// Reactions is optional on the same terms.
	Reactions ReactionPublisher
}

func New(s store.Store, opts Options) *Service {
	if opts.Now == nil {
		opts.Now = time.Now
	}
	return &Service{store: s, analytics: opts.Analytics, reactions: opts.Reactions, now: opts.Now}
}

func (s *Service) GetCounters(ctx context.Context, videoID string) (*domain.Counters, error) {
	if videoID == "" {
		return nil, domain.ErrMissingVideoID
	}
	return s.store.GetCounters(ctx, videoID)
}

func (s *Service) BatchGetCounters(ctx context.Context, videoIDs []string) (map[string]*domain.Counters, error) {
	const maxBatch = 100
	if len(videoIDs) > maxBatch {
		// Refuse rather than silently truncate: a caller that asked for 500 and
		// got 100 back would render a page with missing counters and no signal
		// that anything went wrong.
		return nil, fmt.Errorf("batch size %d exceeds the limit of %d", len(videoIDs), maxBatch)
	}
	return s.store.BatchGetCounters(ctx, videoIDs)
}

// RecordView applies a playback beacon.
//
// Two guards stand between a beacon and the view counter: the event must be
// long enough to be a real view, and its event ID must not have been seen
// before. Pub/Sub is at-least-once, so the second guard is what keeps a
// redelivery from inflating the count.
func (s *Service) RecordView(ctx context.Context, ev domain.ViewEvent) (bool, error) {
	if err := ev.Validate(); err != nil {
		return false, err
	}
	if ev.OccurredAt.IsZero() {
		ev.OccurredAt = s.now().UTC()
	}

	seen, err := s.store.SeenEvent(ctx, ev.EventID, DedupWindow)
	if err != nil {
		// Fail closed on a dedup error. Dropping a view is invisible;
		// double-counting corrupts a number creators are paid on.
		return false, fmt.Errorf("dedup check: %w", err)
	}
	if seen {
		log.FromContext(ctx).Debug("duplicate view event ignored",
			slog.String("event_id", ev.EventID))
		return false, nil
	}

	// The time series records every beacon, including short ones, because
	// buffering and startup samples from a 1-second play are still useful
	// quality signal.
	if err := s.store.RecordViewSample(ctx, ev); err != nil {
		return false, err
	}

	// Emitted after the sample is durably recorded and after dedup, so the
	// stream carries each beacon exactly once even though Pub/Sub delivery
	// into this service is at-least-once. Every beacon goes out, not only the
	// ones long enough to count as a view: rebuffering and startup samples
	// from a one-second play are the quality signal, and filtering them here
	// would leave the pipeline unable to measure the sessions that went worst.
	if s.analytics != nil {
		s.analytics.PublishView(ctx, ev)
	}

	if !ev.CountsAsView() {
		return false, nil
	}
	if err := s.store.IncrementCounter(ctx, ev.VideoID, domain.MetricViews, 1, ev.OccurredAt); err != nil {
		return false, err
	}
	return true, nil
}

// SetReaction records a like/dislike/none and adjusts the derived counters.
//
// The reaction itself is set membership, which makes it idempotent: applying
// "user X likes video Y" twice is the same as applying it once. The counters
// are adjusted by the *delta* between the previous and new state, so a replayed
// request produces a delta of zero rather than a second increment.
func (s *Service) SetReaction(ctx context.Context, userID, videoID string, r domain.Reaction) (*domain.Counters, error) {
	if userID == "" {
		return nil, errors.New("user_id is required")
	}
	if videoID == "" {
		return nil, domain.ErrMissingVideoID
	}

	previous, err := s.store.SetReaction(ctx, userID, videoID, r)
	if err != nil {
		return nil, err
	}
	if previous == r {
		return s.store.GetCounters(ctx, videoID) // no-op replay
	}

	now := s.now().UTC()
	// Withdraw the old reaction before applying the new one, so switching from
	// like to dislike moves one count rather than inflating both.
	if metric, ok := metricFor(previous); ok {
		if err := s.store.IncrementCounter(ctx, videoID, metric, -1, now); err != nil {
			return nil, err
		}
	}
	if metric, ok := metricFor(r); ok {
		if err := s.store.IncrementCounter(ctx, videoID, metric, 1, now); err != nil {
			return nil, err
		}
	}

	// Only on an actual change — the no-op replay above returns before this.
	// Reactions are set by an idempotent PUT that clients retry freely, so
	// announcing per request would notify a creator once per retry.
	if s.reactions != nil {
		s.reactions.PublishReaction(ctx, userID, videoID, r, previous)
	}

	return s.store.GetCounters(ctx, videoID)
}

func (s *Service) GetReaction(ctx context.Context, userID, videoID string) (domain.Reaction, error) {
	if userID == "" || videoID == "" {
		return domain.ReactionNone, nil
	}
	return s.store.GetReaction(ctx, userID, videoID)
}

// SaveProgress checkpoints the viewer's position, which powers "continue
// watching" and the resume point in the player.
func (s *Service) SaveProgress(ctx context.Context, userID, videoID string, positionMS, durationMS int64) (*domain.WatchProgress, error) {
	if userID == "" {
		return nil, errors.New("user_id is required")
	}
	if videoID == "" {
		return nil, domain.ErrMissingVideoID
	}
	if positionMS < 0 {
		positionMS = 0
	}
	// A position past the end means a client bug or a clock problem; clamping
	// keeps "continue watching" from offering to resume past the credits.
	if durationMS > 0 && positionMS > durationMS {
		positionMS = durationMS
	}

	p := &domain.WatchProgress{
		VideoID:    videoID,
		UserID:     userID,
		PositionMS: positionMS,
		DurationMS: durationMS,
		Completed:  domain.IsCompleted(positionMS, durationMS),
		UpdatedAt:  s.now().UTC(),
	}

	if err := s.store.SaveProgress(ctx, p); err != nil {
		return nil, err
	}
	// History is append-only and separate: "where was I" is a point lookup,
	// "what have I watched" is a range scan, and one row cannot serve both.
	if err := s.store.AppendHistory(ctx, p); err != nil {
		log.FromContext(ctx).Warn("could not append watch history",
			slog.String("user_id", userID), slog.String("error", err.Error()))
	}
	return p, nil
}

func (s *Service) GetProgress(ctx context.Context, userID, videoID string) (*domain.WatchProgress, error) {
	p, err := s.store.GetProgress(ctx, userID, videoID)
	if errors.Is(err, domain.ErrNotFound) {
		// Never watched is not an error — it is position zero.
		return &domain.WatchProgress{UserID: userID, VideoID: videoID}, nil
	}
	return p, err
}

func (s *Service) ListHistory(ctx context.Context, userID string, limit int, cursor string) ([]*domain.WatchProgress, string, error) {
	if userID == "" {
		return nil, "", errors.New("user_id is required")
	}
	return s.store.ListHistory(ctx, userID, limit, cursor)
}

// IncrementComments is called by the comment path so the denormalised count
// stays with the other counters.
func (s *Service) IncrementComments(ctx context.Context, videoID string, delta int64) error {
	return s.store.IncrementCounter(ctx, videoID, domain.MetricComments, delta, s.now().UTC())
}

func metricFor(r domain.Reaction) (string, bool) {
	switch r {
	case domain.ReactionLike:
		return domain.MetricLikes, true
	case domain.ReactionDislike:
		return domain.MetricDislikes, true
	default:
		return "", false
	}
}

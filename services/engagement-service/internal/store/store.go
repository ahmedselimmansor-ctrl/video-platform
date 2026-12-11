// Package store persists engagement data in Bigtable.
package store

import (
	"context"
	"time"

	"github.com/ahmedselimmansor-ctrl/video-platform/services/engagement-service/internal/domain"
)

// Store is the persistence port. Keeping the service layer behind this
// interface means the counter and reaction rules are testable without an
// emulator, and the Bigtable key design stays in one place.
type Store interface {
	// IncrementCounter applies an atomic server-side increment. Delta may be
	// negative (a like being withdrawn).
	IncrementCounter(ctx context.Context, videoID, metric string, delta int64, at time.Time) error

	GetCounters(ctx context.Context, videoID string) (*domain.Counters, error)
	BatchGetCounters(ctx context.Context, videoIDs []string) (map[string]*domain.Counters, error)

	// GetReaction returns domain.ReactionNone when the user has not reacted.
	GetReaction(ctx context.Context, userID, videoID string) (domain.Reaction, error)
	// SetReaction writes set membership and returns the previous value so the
	// caller can compute the counter delta.
	SetReaction(ctx context.Context, userID, videoID string, r domain.Reaction) (domain.Reaction, error)

	SaveProgress(ctx context.Context, p *domain.WatchProgress) error
	GetProgress(ctx context.Context, userID, videoID string) (*domain.WatchProgress, error)
	AppendHistory(ctx context.Context, p *domain.WatchProgress) error
	ListHistory(ctx context.Context, userID string, limit int, cursor string) ([]*domain.WatchProgress, string, error)

	// RecordViewSample writes the per-minute time series the creator dashboard
	// reads.
	RecordViewSample(ctx context.Context, ev domain.ViewEvent) error

	// SeenEvent reports whether an event ID has already been applied, and marks
	// it seen. This is the last line of defence against at-least-once
	// redelivery; Dataflow deduplicates the analytics copy separately.
	SeenEvent(ctx context.Context, eventID string, ttl time.Duration) (bool, error)

	Close() error
}

// Package service assembles feeds from materialised rows and read-time merges.
package service

import (
	"context"
	"errors"
	"log/slog"
	"sort"
	"time"

	"github.com/ahmedselimmansor-ctrl/video-platform/services/feed-service/internal/fanout"
	"github.com/ahmedselimmansor-ctrl/video-platform/services/feed-service/internal/store"
	"github.com/ahmedselimmansor-ctrl/video-platform/services/pkg/breaker"
	"github.com/ahmedselimmansor-ctrl/video-platform/services/pkg/log"
)

// Ranker scores and orders candidate items. recommendation-service implements
// it over gRPC; the chronological fallback implements it locally.
type Ranker interface {
	Rank(ctx context.Context, userID string, candidates []fanout.Item) ([]fanout.Item, error)
}

// CelebrityWindow bounds how far back read-time fan-out looks. Beyond this a
// large channel's upload is old enough that it belongs in search, not the feed.
const CelebrityWindow = 7 * 24 * time.Hour

// EventPublisher announces subscription-graph changes.
//
// Separate from the store because the failure modes differ. A store failure
// means the subscription did not happen and has to fail the request; a publish
// failure means a notification was missed, and refusing the subscribe over that
// would be a worse outcome than the missed notification.
type EventPublisher interface {
	// PublishSubscribed must not block on network I/O. Implementations hand off
	// to a batching client and report failures out of band.
	PublishSubscribed(ctx context.Context, subscriberID, channelID, notify string)
}

type Service struct {
	store   store.Store
	fanner  *fanout.Fanner
	ranker  Ranker
	events  EventPublisher
	breaker *breaker.Breaker
	now     func() time.Time
}

type Options struct {
	Ranker Ranker
	Now    func() time.Time

	// Events is optional. Left nil — in tests, and locally where there is no
	// Pub/Sub — subscriptions are recorded and simply not announced, rather
	// than the service refusing to start.
	Events EventPublisher
}

func New(s store.Store, f *fanout.Fanner, opts Options) *Service {
	if opts.Now == nil {
		opts.Now = time.Now
	}
	return &Service{
		store:  s,
		fanner: f,
		ranker: opts.Ranker,
		events: opts.Events,
		// The ranker is an optional enhancement. When it is unhealthy the feed
		// degrades to chronological rather than failing — a feed is a
		// suggestion, and a slow suggestion is worse than a plain one.
		breaker: breaker.New(breaker.Config{Name: "recommendation", OpenFor: 10 * time.Second}),
		now:     opts.Now,
	}
}

// HomeFeed returns the personalised feed.
//
// It merges two sources: rows written into the user's feed at upload time
// (small channels) and recent uploads from large channels merged at read time.
// The merge is what makes the hybrid fan-out invisible to the caller.
func (s *Service) HomeFeed(ctx context.Context, userID string, limit int, cursor string) ([]fanout.Item, string, error) {
	if userID == "" {
		return nil, "", errors.New("user_id is required")
	}
	limit = clampLimit(limit)

	materialised, next, err := s.store.ReadFeed(ctx, userID, limit, cursor)
	if err != nil {
		return nil, "", err
	}

	candidates := materialised

	// Read-time fan-out only applies to the first page: merging celebrity
	// uploads into deep pages would break cursor stability for no benefit.
	if cursor == "" {
		celebrity, err := s.celebrityItems(ctx, userID, limit)
		if err != nil {
			log.FromContext(ctx).Warn("could not merge large-channel uploads",
				slog.String("error", err.Error()))
		} else {
			candidates = dedupe(append(candidates, celebrity...))
		}
	}

	ranked := s.rank(ctx, userID, candidates)
	if len(ranked) > limit {
		ranked = ranked[:limit]
		next = ranked[len(ranked)-1].VideoID
	}
	return ranked, next, nil
}

// SubscriptionFeed is strictly chronological and never ranked — users who open
// it are explicitly asking for "everything, in order".
func (s *Service) SubscriptionFeed(ctx context.Context, userID string, limit int, cursor string) ([]fanout.Item, string, error) {
	if userID == "" {
		return nil, "", errors.New("user_id is required")
	}
	limit = clampLimit(limit)

	items, next, err := s.store.ReadFeed(ctx, userID, limit, cursor)
	if err != nil {
		return nil, "", err
	}
	if cursor == "" {
		celebrity, err := s.celebrityItems(ctx, userID, limit)
		if err == nil {
			items = dedupe(append(items, celebrity...))
			sort.SliceStable(items, func(i, j int) bool {
				return items[i].PublishedAt.After(items[j].PublishedAt)
			})
			if len(items) > limit {
				items = items[:limit]
				next = items[len(items)-1].VideoID
			}
		}
	}
	return items, next, nil
}

// Trending is the same for everyone in a country, which is what makes it both
// cacheable at the edge and the correct fallback for an anonymous viewer.
func (s *Service) Trending(ctx context.Context, country string, limit int, cursor string) ([]fanout.Item, string, error) {
	if country == "" {
		country = "US"
	}
	return s.store.ReadTrending(ctx, country, clampLimit(limit), cursor)
}

func (s *Service) SubscriberCount(ctx context.Context, channelID string) (int64, error) {
	if channelID == "" {
		return 0, errors.New("channel_id is required")
	}
	return s.store.CountSubscribers(ctx, channelID)
}

// ViewerContext returns what feed-service owns about a viewer: the subscription
// graph, and the categories implied by it.
//
// Watch history deliberately is not here. It belongs to engagement-service, and
// fetching it would turn this into a fan-in endpoint that fails whenever either
// dependency does — the recommender calls both concurrently instead.
func (s *Service) ViewerContext(ctx context.Context, userID string) ([]string, []string, error) {
	if userID == "" {
		return nil, nil, errors.New("user_id is required")
	}

	channels, err := s.store.ListSubscriptions(ctx, userID)
	if err != nil {
		return nil, nil, err
	}

	categories, err := s.store.PreferredCategories(ctx, userID)
	if err != nil {
		// Categories are an enhancement to ranking, not a requirement. Losing
		// them costs relevance, not the feed.
		log.FromContext(ctx).Warn("could not read preferred categories",
			slog.String("user_id", userID), slog.String("error", err.Error()))
		categories = nil
	}

	return channels, categories, nil
}

func (s *Service) FanOut(ctx context.Context, channelID string, item fanout.Item) (fanout.Result, error) {
	return s.fanner.FanOut(ctx, channelID, item)
}

func (s *Service) Subscribe(ctx context.Context, subscriberID, channelID, notify string) (int64, error) {
	if subscriberID == channelID {
		return 0, errors.New("a channel cannot subscribe to itself")
	}

	count, err := s.store.Subscribe(ctx, subscriberID, channelID, notify)
	if err != nil {
		return count, err
	}

	// Announced only after the write succeeds, so no notification can claim a
	// subscriber the graph does not have.
	if s.events != nil {
		s.events.PublishSubscribed(ctx, subscriberID, channelID, notify)
	}
	return count, nil
}

func (s *Service) Unsubscribe(ctx context.Context, subscriberID, channelID string) (int64, error) {
	return s.store.Unsubscribe(ctx, subscriberID, channelID)
}

func (s *Service) celebrityItems(ctx context.Context, userID string, limit int) ([]fanout.Item, error) {
	channels, err := s.store.ListSubscriptions(ctx, userID)
	if err != nil {
		return nil, err
	}
	if len(channels) == 0 {
		return nil, nil
	}
	return s.store.ReadCelebrityUploads(ctx, channels, s.now().Add(-CelebrityWindow), limit)
}

// rank applies the recommendation ranker, falling back to chronological order
// whenever it is unavailable, slow, or returns nothing usable.
func (s *Service) rank(ctx context.Context, userID string, candidates []fanout.Item) []fanout.Item {
	if s.ranker == nil || len(candidates) == 0 {
		return chronological(candidates)
	}

	ranked, err := breaker.DoValue(s.breaker, func() ([]fanout.Item, error) {
		rankCtx, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
		defer cancel()
		return s.ranker.Rank(rankCtx, userID, candidates)
	})
	if err != nil || len(ranked) == 0 {
		if err != nil && !errors.Is(err, breaker.ErrOpen) {
			log.FromContext(ctx).Warn("ranking failed, serving chronological",
				slog.String("error", err.Error()))
		}
		return chronological(candidates)
	}
	return ranked
}

func chronological(items []fanout.Item) []fanout.Item {
	out := append([]fanout.Item(nil), items...)
	sort.SliceStable(out, func(i, j int) bool {
		return out[i].PublishedAt.After(out[j].PublishedAt)
	})
	return out
}

// dedupe keeps the first occurrence of each video. A video can legitimately
// appear twice when a channel crosses the fan-out threshold between the write
// and the read.
func dedupe(items []fanout.Item) []fanout.Item {
	seen := make(map[string]struct{}, len(items))
	out := items[:0]
	for _, it := range items {
		if _, dup := seen[it.VideoID]; dup {
			continue
		}
		seen[it.VideoID] = struct{}{}
		out = append(out, it)
	}
	return out
}

func clampLimit(limit int) int {
	switch {
	case limit <= 0:
		return 20
	case limit > 100:
		return 100
	default:
		return limit
	}
}

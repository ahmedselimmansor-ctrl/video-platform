// Package store persists subscriptions and materialised feeds.
//
// In production this is Bigtable (row keys in docs/02-data-model.md); the
// in-memory implementation here backs local development and tests and
// reproduces the same ordering semantics.
package store

import (
	"context"
	"sort"
	"sync"
	"time"

	"github.com/ahmedselimmansor-ctrl/video-platform/services/feed-service/internal/fanout"
)

// Store combines the ports feed-service needs. Splitting them further would
// mean three interfaces implemented by one type in every environment.
type Store interface {
	fanout.SubscriberSource
	fanout.FeedWriter

	Subscribe(ctx context.Context, subscriberID, channelID, notify string) (int64, error)
	Unsubscribe(ctx context.Context, subscriberID, channelID string) (int64, error)
	ListSubscriptions(ctx context.Context, subscriberID string) ([]string, error)

	// ReadFeed returns materialised rows, newest first.
	ReadFeed(ctx context.Context, userID string, limit int, cursor string) ([]fanout.Item, string, error)
	// ReadCelebrityUploads returns recent uploads from large channels the user
	// subscribes to; these were never written into the user's feed.
	ReadCelebrityUploads(ctx context.Context, channelIDs []string, since time.Time, limit int) ([]fanout.Item, error)

	// ReadTrending returns the per-country trending list.
	ReadTrending(ctx context.Context, country string, limit int, cursor string) ([]fanout.Item, string, error)
	// RecordTrending replaces a country's trending list. Written by the
	// analytics job, not by the request path.
	RecordTrending(ctx context.Context, country string, items []fanout.Item) error

	// PreferredCategories are derived from what the viewer subscribes to.
	PreferredCategories(ctx context.Context, userID string) ([]string, error)

	Close() error
}

type Memory struct {
	mu sync.RWMutex
	// channelID -> ordered subscriber IDs
	subscribers map[string][]string
	// subscriberID -> channelIDs
	subscriptions map[string][]string
	// userID -> feed items, newest first
	feeds map[string][]fanout.Item
	// channelID -> recent uploads, newest first
	celebrity map[string][]fanout.Item
	// country -> trending list, highest first
	trending map[string][]fanout.Item
	// channelID -> category, used to derive a viewer's preferred categories
	channelCategory map[string]string
}

func NewMemory() *Memory {
	return &Memory{
		subscribers:     map[string][]string{},
		subscriptions:   map[string][]string{},
		feeds:           map[string][]fanout.Item{},
		celebrity:       map[string][]fanout.Item{},
		trending:        map[string][]fanout.Item{},
		channelCategory: map[string]string{},
	}
}

func (m *Memory) Close() error { return nil }

func (m *Memory) CountSubscribers(_ context.Context, channelID string) (int64, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return int64(len(m.subscribers[channelID])), nil
}

func (m *Memory) EachSubscriberBatch(ctx context.Context, channelID string, batchSize int, fn func([]string) error) error {
	m.mu.RLock()
	all := append([]string(nil), m.subscribers[channelID]...)
	m.mu.RUnlock()

	if batchSize <= 0 {
		batchSize = fanout.BatchSize
	}
	for start := 0; start < len(all); start += batchSize {
		if err := ctx.Err(); err != nil {
			return err
		}
		end := min(start+batchSize, len(all))
		if err := fn(all[start:end]); err != nil {
			return err
		}
	}
	return nil
}

func (m *Memory) WriteBatch(_ context.Context, userIDs []string, item fanout.Item) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	for _, uid := range userIDs {
		// Keyed by (user, published_at, video_id), so replaying a fan-out
		// overwrites rather than duplicating.
		replaced := false
		for i := range m.feeds[uid] {
			if m.feeds[uid][i].VideoID == item.VideoID {
				m.feeds[uid][i] = item
				replaced = true
				break
			}
		}
		if !replaced {
			m.feeds[uid] = append(m.feeds[uid], item)
		}
		sortNewestFirst(m.feeds[uid])
	}
	return nil
}

func (m *Memory) MarkCelebrityUpload(_ context.Context, channelID string, item fanout.Item) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	for i := range m.celebrity[channelID] {
		if m.celebrity[channelID][i].VideoID == item.VideoID {
			m.celebrity[channelID][i] = item
			return nil
		}
	}
	m.celebrity[channelID] = append(m.celebrity[channelID], item)
	sortNewestFirst(m.celebrity[channelID])
	return nil
}

func (m *Memory) Subscribe(_ context.Context, subscriberID, channelID, _ string) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if !contains(m.subscribers[channelID], subscriberID) {
		m.subscribers[channelID] = append(m.subscribers[channelID], subscriberID)
	}
	if !contains(m.subscriptions[subscriberID], channelID) {
		m.subscriptions[subscriberID] = append(m.subscriptions[subscriberID], channelID)
	}
	return int64(len(m.subscribers[channelID])), nil
}

func (m *Memory) Unsubscribe(_ context.Context, subscriberID, channelID string) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.subscribers[channelID] = remove(m.subscribers[channelID], subscriberID)
	m.subscriptions[subscriberID] = remove(m.subscriptions[subscriberID], channelID)
	return int64(len(m.subscribers[channelID])), nil
}

func (m *Memory) ListSubscriptions(_ context.Context, subscriberID string) ([]string, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return append([]string(nil), m.subscriptions[subscriberID]...), nil
}

func (m *Memory) ReadFeed(_ context.Context, userID string, limit int, cursor string) ([]fanout.Item, string, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	rows := m.feeds[userID]
	start := 0
	if cursor != "" {
		for i, it := range rows {
			if it.VideoID == cursor {
				start = i + 1
				break
			}
		}
	}
	if start >= len(rows) {
		return nil, "", nil
	}

	end := min(start+limit, len(rows))
	page := append([]fanout.Item(nil), rows[start:end]...)

	next := ""
	if end < len(rows) {
		next = page[len(page)-1].VideoID
	}
	return page, next, nil
}

func (m *Memory) ReadCelebrityUploads(_ context.Context, channelIDs []string, since time.Time, limit int) ([]fanout.Item, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	var out []fanout.Item
	for _, ch := range channelIDs {
		for _, it := range m.celebrity[ch] {
			if it.PublishedAt.After(since) {
				out = append(out, it)
			}
		}
	}
	sortNewestFirst(out)
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (m *Memory) ReadTrending(_ context.Context, country string, limit int, cursor string) ([]fanout.Item, string, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	rows := m.trending[country]

	start := 0
	if cursor != "" {
		for i, it := range rows {
			if it.VideoID == cursor {
				start = i + 1
				break
			}
		}
	}
	if start >= len(rows) {
		return nil, "", nil
	}

	end := min(start+limit, len(rows))
	page := append([]fanout.Item(nil), rows[start:end]...)

	next := ""
	if end < len(rows) {
		next = page[len(page)-1].VideoID
	}
	return page, next, nil
}

func (m *Memory) RecordTrending(_ context.Context, country string, items []fanout.Item) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	// Replace rather than merge: trending is a ranked snapshot, and merging two
	// snapshots produces an ordering that reflects neither.
	m.trending[country] = append([]fanout.Item(nil), items...)
	return nil
}

// PreferredCategories derives a viewer's interests from the categories of the
// channels they subscribe to, most-subscribed first.
//
// Derived rather than stored: an explicit preference list goes stale the moment
// someone's taste changes, and nobody maintains one.
func (m *Memory) PreferredCategories(_ context.Context, userID string) ([]string, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	counts := map[string]int{}
	for _, channelID := range m.subscriptions[userID] {
		if category := m.channelCategory[channelID]; category != "" {
			counts[category]++
		}
	}

	categories := make([]string, 0, len(counts))
	for category := range counts {
		categories = append(categories, category)
	}
	sort.Slice(categories, func(i, j int) bool {
		if counts[categories[i]] == counts[categories[j]] {
			return categories[i] < categories[j]
		}
		return counts[categories[i]] > counts[categories[j]]
	})
	return categories, nil
}

// SetChannelCategory is test and seed support.
func (m *Memory) SetChannelCategory(channelID, category string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.channelCategory[channelID] = category
}

func sortNewestFirst(items []fanout.Item) {
	sort.SliceStable(items, func(i, j int) bool {
		if items[i].PublishedAt.Equal(items[j].PublishedAt) {
			// A stable tiebreak keeps pagination cursors meaningful when two
			// videos share a publish timestamp.
			return items[i].VideoID > items[j].VideoID
		}
		return items[i].PublishedAt.After(items[j].PublishedAt)
	})
}

func contains(xs []string, x string) bool {
	for _, v := range xs {
		if v == x {
			return true
		}
	}
	return false
}

func remove(xs []string, x string) []string {
	out := xs[:0]
	for _, v := range xs {
		if v != x {
			out = append(out, v)
		}
	}
	return out
}

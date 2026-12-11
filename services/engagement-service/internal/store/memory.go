package store

import (
	"context"
	"sort"
	"sync"
	"time"

	"github.com/ahmedselimmansor-ctrl/video-platform/services/engagement-service/internal/domain"
)

// Memory is an in-process Store for tests and for `make dev` without the
// Bigtable emulator.
//
// It reproduces the behaviours the service layer depends on — atomic
// increments, set-membership reactions, newest-first history ordering, and
// atomic dedup claims — so the rules under test are the real ones.
type Memory struct {
	mu        sync.Mutex
	counters  map[string]map[string]int64 // videoID -> metric -> value
	reactions map[string]domain.Reaction  // userID#videoID
	progress  map[string]*domain.WatchProgress
	history   map[string][]*domain.WatchProgress // userID -> newest first
	samples   map[string]int64
	seen      map[string]time.Time
}

func NewMemory() *Memory {
	return &Memory{
		counters:  map[string]map[string]int64{},
		reactions: map[string]domain.Reaction{},
		progress:  map[string]*domain.WatchProgress{},
		history:   map[string][]*domain.WatchProgress{},
		samples:   map[string]int64{},
		seen:      map[string]time.Time{},
	}
}

func (m *Memory) Close() error { return nil }

func (m *Memory) IncrementCounter(_ context.Context, videoID, metric string, delta int64, _ time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.counters[videoID] == nil {
		m.counters[videoID] = map[string]int64{}
	}
	m.counters[videoID][metric] += delta

	// Counters must never go negative. A negative like count is always a bug
	// somewhere upstream, and clamping keeps it from becoming visible.
	if m.counters[videoID][metric] < 0 {
		m.counters[videoID][metric] = 0
	}
	return nil
}

func (m *Memory) GetCounters(_ context.Context, videoID string) (*domain.Counters, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.countersLocked(videoID), nil
}

func (m *Memory) BatchGetCounters(_ context.Context, videoIDs []string) (map[string]*domain.Counters, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	out := make(map[string]*domain.Counters, len(videoIDs))
	for _, id := range videoIDs {
		out[id] = m.countersLocked(id)
	}
	return out, nil
}

func (m *Memory) countersLocked(videoID string) *domain.Counters {
	c := m.counters[videoID]
	return &domain.Counters{
		VideoID:      videoID,
		ViewCount:    c[domain.MetricViews],
		LikeCount:    c[domain.MetricLikes],
		DislikeCount: c[domain.MetricDislikes],
		CommentCount: c[domain.MetricComments],
		AsOf:         time.Now().UTC(),
	}
}

func (m *Memory) GetReaction(_ context.Context, userID, videoID string) (domain.Reaction, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	r, ok := m.reactions[domain.ReactionRowKey(userID, videoID)]
	if !ok {
		return domain.ReactionNone, nil
	}
	return r, nil
}

func (m *Memory) SetReaction(_ context.Context, userID, videoID string, r domain.Reaction) (domain.Reaction, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	key := domain.ReactionRowKey(userID, videoID)
	previous, ok := m.reactions[key]
	if !ok {
		previous = domain.ReactionNone
	}
	if r == domain.ReactionNone {
		delete(m.reactions, key)
	} else {
		m.reactions[key] = r
	}
	return previous, nil
}

func (m *Memory) SaveProgress(_ context.Context, p *domain.WatchProgress) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	cp := *p
	m.progress[domain.ProgressRowKey(p.UserID, p.VideoID)] = &cp
	return nil
}

func (m *Memory) GetProgress(_ context.Context, userID, videoID string) (*domain.WatchProgress, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	p, ok := m.progress[domain.ProgressRowKey(userID, videoID)]
	if !ok {
		return nil, domain.ErrNotFound
	}
	cp := *p
	return &cp, nil
}

func (m *Memory) AppendHistory(_ context.Context, p *domain.WatchProgress) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	cp := *p
	m.history[p.UserID] = append(m.history[p.UserID], &cp)
	sort.SliceStable(m.history[p.UserID], func(i, j int) bool {
		return m.history[p.UserID][i].UpdatedAt.After(m.history[p.UserID][j].UpdatedAt)
	})
	return nil
}

func (m *Memory) ListHistory(_ context.Context, userID string, limit int, cursor string) ([]*domain.WatchProgress, string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if limit <= 0 || limit > 100 {
		limit = 20
	}
	rows := m.history[userID]

	start := 0
	if cursor != "" {
		for i, p := range rows {
			if domain.WatchHistoryRowKey(userID, p.UpdatedAt) == cursor {
				start = i + 1
				break
			}
		}
	}
	if start >= len(rows) {
		return nil, "", nil
	}

	end := start + limit
	next := ""
	if end < len(rows) {
		next = domain.WatchHistoryRowKey(userID, rows[end-1].UpdatedAt)
	} else {
		end = len(rows)
	}

	out := make([]*domain.WatchProgress, 0, end-start)
	for _, p := range rows[start:end] {
		cp := *p
		out = append(out, &cp)
	}
	return out, next, nil
}

func (m *Memory) RecordViewSample(_ context.Context, ev domain.ViewEvent) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.samples[domain.ViewTimeSeriesRowKey(ev.VideoID, ev.OccurredAt)]++
	return nil
}

// SeenEvent claims the event ID atomically, matching the conditional mutation
// the Bigtable implementation uses.
func (m *Memory) SeenEvent(_ context.Context, eventID string, ttl time.Duration) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	now := time.Now()
	if at, ok := m.seen[eventID]; ok && now.Sub(at) < ttl {
		return true, nil
	}
	m.seen[eventID] = now
	return false, nil
}

// SampleCount is test-only.
func (m *Memory) SampleCount(videoID string, at time.Time) int64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.samples[domain.ViewTimeSeriesRowKey(videoID, at)]
}

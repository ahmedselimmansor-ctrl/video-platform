package repo

import (
	"context"
	"sort"
	"sync"
	"time"

	"github.com/ahmedselimmansor-ctrl/video-platform/services/upload-service/internal/domain"
)

// Memory is an in-process Repository for tests and `make dev` without a
// database. It reproduces the unique constraint on (user_id, idempotency_key)
// so idempotency behaviour is exercised the same way it is in production.
type Memory struct {
	mu       sync.RWMutex
	sessions map[string]*domain.Session
	byIdem   map[string]string // userID|key -> sessionID
}

func NewMemory() *Memory {
	return &Memory{
		sessions: map[string]*domain.Session{},
		byIdem:   map[string]string{},
	}
}

func idemIndexKey(userID, key string) string { return userID + "|" + key }

func (m *Memory) Create(_ context.Context, s *domain.Session) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if s.IdempotencyKey != "" {
		if _, exists := m.byIdem[idemIndexKey(s.UserID, s.IdempotencyKey)]; exists {
			return ErrDuplicateIdempotencyKey
		}
		m.byIdem[idemIndexKey(s.UserID, s.IdempotencyKey)] = s.SessionID
	}

	cp := *s
	m.sessions[s.SessionID] = &cp
	return nil
}

func (m *Memory) FindByIdempotencyKey(_ context.Context, userID, key string) (*domain.Session, error) {
	if key == "" {
		return nil, nil
	}
	m.mu.RLock()
	defer m.mu.RUnlock()

	id, ok := m.byIdem[idemIndexKey(userID, key)]
	if !ok {
		return nil, nil
	}
	cp := *m.sessions[id]
	return &cp, nil
}

func (m *Memory) Get(_ context.Context, sessionID string) (*domain.Session, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	s, ok := m.sessions[sessionID]
	if !ok {
		return nil, domain.ErrSessionNotFound
	}
	cp := *s
	return &cp, nil
}

func (m *Memory) UpdateProgress(_ context.Context, sessionID string, received int64, status domain.Status) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	s, ok := m.sessions[sessionID]
	if !ok {
		return domain.ErrSessionNotFound
	}
	if s.IsTerminal() {
		return domain.ErrSessionTerminal
	}
	s.ReceivedSize = received
	s.Status = status
	return nil
}

func (m *Memory) MarkCompleted(_ context.Context, sessionID string, size int64, at time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	s, ok := m.sessions[sessionID]
	if !ok {
		return domain.ErrSessionNotFound
	}
	if s.Status == domain.StatusCompleted {
		return nil // replay of the finalize event
	}
	s.Status = domain.StatusCompleted
	s.ReceivedSize = size
	s.CompletedAt = &at
	return nil
}

func (m *Memory) UpdateStatus(_ context.Context, sessionID string, status domain.Status) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	s, ok := m.sessions[sessionID]
	if !ok {
		return domain.ErrSessionNotFound
	}
	s.Status = status
	return nil
}

func (m *Memory) CountRecentUploads(_ context.Context, userID string, since time.Time) (int, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	n := 0
	for _, s := range m.sessions {
		if s.UserID == userID && !s.CreatedAt.Before(since) && s.Status != domain.StatusAborted {
			n++
		}
	}
	return n, nil
}

func (m *Memory) ListExpired(_ context.Context, before time.Time, limit int) ([]*domain.Session, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	var out []*domain.Session
	for _, s := range m.sessions {
		if s.ExpiresAt.Before(before) &&
			(s.Status == domain.StatusPending || s.Status == domain.StatusInProgress) {
			cp := *s
			out = append(out, &cp)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ExpiresAt.Before(out[j].ExpiresAt) })
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

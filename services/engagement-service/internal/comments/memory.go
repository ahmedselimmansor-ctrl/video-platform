package comments

import (
	"context"
	"sort"
	"sync"
	"time"

	"github.com/google/uuid"
)

// Memory is an in-process Repository for tests and for `make dev` without
// Postgres. It reproduces the keyset ordering and the reply-count bookkeeping
// so the rules under test are the real ones.
type Memory struct {
	mu       sync.RWMutex
	comments map[string]*Comment
}

func NewMemory() *Memory {
	return &Memory{comments: map[string]*Comment{}}
}

func (m *Memory) Create(_ context.Context, c *Comment) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if c.CommentID == "" {
		c.CommentID = uuid.NewString()
	}

	if c.IsReply() {
		parent, ok := m.comments[*c.ParentID]
		if !ok || parent.Status == StatusRemoved {
			return ErrParentNotFound
		}
		parent.ReplyCount++
	}

	cp := *c
	m.comments[c.CommentID] = &cp
	return nil
}

func (m *Memory) Get(_ context.Context, commentID string) (*Comment, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	c, ok := m.comments[commentID]
	if !ok {
		return nil, ErrNotFound
	}
	cp := *c
	return &cp, nil
}

func (m *Memory) Update(_ context.Context, commentID, body string, editedAt time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	c, ok := m.comments[commentID]
	if !ok || c.Status == StatusRemoved {
		return ErrNotFound
	}
	c.Body = body
	c.EditedAt = &editedAt
	return nil
}

func (m *Memory) SoftDelete(_ context.Context, commentID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	c, ok := m.comments[commentID]
	if !ok {
		return ErrNotFound
	}
	// Keep the row: hard-deleting a comment with replies orphans the thread
	// and leaves the parent's reply count wrong.
	c.Status = StatusRemoved
	c.Body = ""
	return nil
}

func (m *Memory) ListTopLevel(_ context.Context, videoID string, limit int, cursor string) ([]*Comment, string, error) {
	at, id, err := decodeCursor(cursor)
	if err != nil {
		return nil, "", err
	}

	m.mu.RLock()
	defer m.mu.RUnlock()

	var matched []*Comment
	for _, c := range m.comments {
		if c.VideoID != videoID || c.IsReply() || c.Status == StatusRemoved {
			continue
		}
		matched = append(matched, c)
	}

	// Newest first, with the ID as a stable tiebreak so two comments posted in
	// the same instant do not swap places between pages.
	sort.Slice(matched, func(i, j int) bool {
		if matched[i].CreatedAt.Equal(matched[j].CreatedAt) {
			return matched[i].CommentID > matched[j].CommentID
		}
		return matched[i].CreatedAt.After(matched[j].CreatedAt)
	})

	return page(matched, limit, at, id, true)
}

func (m *Memory) ListReplies(_ context.Context, parentID string, limit int, cursor string) ([]*Comment, string, error) {
	at, id, err := decodeCursor(cursor)
	if err != nil {
		return nil, "", err
	}

	m.mu.RLock()
	defer m.mu.RUnlock()

	var matched []*Comment
	for _, c := range m.comments {
		if !c.IsReply() || *c.ParentID != parentID || c.Status == StatusRemoved {
			continue
		}
		matched = append(matched, c)
	}

	// Oldest first: a conversation reads forwards.
	sort.Slice(matched, func(i, j int) bool {
		if matched[i].CreatedAt.Equal(matched[j].CreatedAt) {
			return matched[i].CommentID < matched[j].CommentID
		}
		return matched[i].CreatedAt.Before(matched[j].CreatedAt)
	})

	return page(matched, limit, at, id, false)
}

func page(items []*Comment, limit int, at *time.Time, id string, descending bool) ([]*Comment, string, error) {
	start := 0
	if at != nil {
		for i, c := range items {
			after := c.CreatedAt.After(*at) || (c.CreatedAt.Equal(*at) && c.CommentID > id)
			before := c.CreatedAt.Before(*at) || (c.CreatedAt.Equal(*at) && c.CommentID < id)

			if (descending && before) || (!descending && after) {
				start = i
				break
			}
			start = i + 1
		}
	}
	if start >= len(items) {
		return nil, "", nil
	}

	end := start + limit
	next := ""
	if end < len(items) {
		last := items[end-1]
		next = encodeCursor(last.CreatedAt, last.CommentID)
	} else {
		end = len(items)
	}

	out := make([]*Comment, 0, end-start)
	for _, c := range items[start:end] {
		cp := *c
		out = append(out, &cp)
	}
	return out, next, nil
}

func (m *Memory) CountForVideo(_ context.Context, videoID string) (int64, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	var n int64
	for _, c := range m.comments {
		if c.VideoID == videoID && c.Status == StatusVisible {
			n++
		}
	}
	return n, nil
}

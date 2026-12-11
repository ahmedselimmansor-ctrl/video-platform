package comments

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"

	"github.com/ahmedselimmansor-ctrl/video-platform/services/pkg/log"
)

// CounterSink lets a comment count feed the same counter store as views and
// likes, so the watch page reads all four from one place.
type CounterSink interface {
	IncrementComments(ctx context.Context, videoID string, delta int64) error
}

type Service struct {
	repo     Repository
	counters CounterSink
	now      func() time.Time
}

type Options struct {
	Counters CounterSink
	Now      func() time.Time
}

func NewService(repo Repository, opts Options) *Service {
	if opts.Now == nil {
		opts.Now = time.Now
	}
	return &Service{repo: repo, counters: opts.Counters, now: opts.Now}
}

type CreateRequest struct {
	VideoID  string
	AuthorID string
	// ParentID is empty for a top-level comment.
	ParentID string
	Body     string
}

// Create posts a comment or a reply.
func (s *Service) Create(ctx context.Context, req CreateRequest) (*Comment, error) {
	if req.VideoID == "" {
		return nil, errors.New("video_id is required")
	}
	if req.AuthorID == "" {
		return nil, errors.New("author_id is required")
	}

	body := NormaliseBody(req.Body)
	if err := ValidateBody(body); err != nil {
		return nil, err
	}

	var parentID *string
	if req.ParentID != "" {
		parent, err := s.repo.Get(ctx, req.ParentID)
		if err != nil {
			if errors.Is(err, ErrNotFound) {
				return nil, ErrParentNotFound
			}
			return nil, err
		}
		// Depth is capped at one. Arbitrary nesting is unreadable on a phone
		// and turns the read query into a recursive CTE.
		if parent.IsReply() {
			return nil, ErrNestingTooDeep
		}
		if parent.VideoID != req.VideoID {
			return nil, ErrParentNotFound
		}
		parentID = &req.ParentID
	}

	comment := &Comment{
		CommentID: uuid.NewString(),
		VideoID:   req.VideoID,
		AuthorID:  req.AuthorID,
		ParentID:  parentID,
		Body:      body,
		Status:    StatusVisible,
		CreatedAt: s.now().UTC(),
	}

	if err := s.repo.Create(ctx, comment); err != nil {
		return nil, err
	}

	// Best-effort. The comment is already durable, and a counter that lags by
	// a reconciliation cycle is not worth failing the write for.
	s.adjustCount(ctx, req.VideoID, 1)
	return comment, nil
}

// Edit rewrites a comment inside its edit window.
func (s *Service) Edit(ctx context.Context, commentID, actorID, body string) (*Comment, error) {
	comment, err := s.repo.Get(ctx, commentID)
	if err != nil {
		return nil, err
	}
	if err := comment.CanEdit(actorID, s.now()); err != nil {
		return nil, err
	}

	normalised := NormaliseBody(body)
	if err := ValidateBody(normalised); err != nil {
		return nil, err
	}

	editedAt := s.now().UTC()
	if err := s.repo.Update(ctx, commentID, normalised, editedAt); err != nil {
		return nil, err
	}

	comment.Body = normalised
	comment.EditedAt = &editedAt
	return comment, nil
}

// Delete removes a comment. The author may always delete; a moderator may
// delete anyone's.
func (s *Service) Delete(ctx context.Context, commentID, actorID string, isModerator bool) error {
	comment, err := s.repo.Get(ctx, commentID)
	if err != nil {
		return err
	}
	if comment.AuthorID != actorID && !isModerator {
		return ErrNotAuthor
	}
	if comment.Status == StatusRemoved {
		return nil // idempotent
	}

	if err := s.repo.SoftDelete(ctx, commentID); err != nil {
		return err
	}
	s.adjustCount(ctx, comment.VideoID, -1)
	return nil
}

type Page struct {
	Items      []*Comment
	NextCursor string
}

// List returns a video's top-level comments, filtered to what this viewer may
// see.
func (s *Service) List(ctx context.Context, videoID, viewerID string, limit int, cursor string) (*Page, error) {
	if videoID == "" {
		return nil, errors.New("video_id is required")
	}

	items, next, err := s.repo.ListTopLevel(ctx, videoID, clampLimit(limit), cursor)
	if err != nil {
		return nil, err
	}
	return &Page{Items: filterVisible(items, viewerID), NextCursor: next}, nil
}

func (s *Service) ListReplies(ctx context.Context, parentID, viewerID string, limit int, cursor string) (*Page, error) {
	if parentID == "" {
		return nil, errors.New("parent_id is required")
	}

	items, next, err := s.repo.ListReplies(ctx, parentID, clampLimit(limit), cursor)
	if err != nil {
		return nil, err
	}
	return &Page{Items: filterVisible(items, viewerID), NextCursor: next}, nil
}

// Reconcile recomputes the comment counter from the source of truth. Run
// periodically, because the incremental adjustments above are best-effort.
func (s *Service) Reconcile(ctx context.Context, videoID string) (int64, error) {
	count, err := s.repo.CountForVideo(ctx, videoID)
	if err != nil {
		return 0, err
	}
	return count, nil
}

func (s *Service) adjustCount(ctx context.Context, videoID string, delta int64) {
	if s.counters == nil {
		return
	}
	if err := s.counters.IncrementComments(ctx, videoID, delta); err != nil {
		log.FromContext(ctx).Warn("could not adjust comment counter",
			slog.String("video_id", videoID), slog.String("error", err.Error()))
	}
}

func filterVisible(items []*Comment, viewerID string) []*Comment {
	out := items[:0]
	for _, c := range items {
		if c.VisibleTo(viewerID) {
			out = append(out, c)
		}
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

// ErrorStatus maps a comment error to an HTTP status, used by the REST layer.
func ErrorStatus(err error) (int, string) {
	switch {
	case errors.Is(err, ErrNotFound):
		return 404, "comment not found"
	case errors.Is(err, ErrParentNotFound):
		return 404, "the comment being replied to does not exist"
	case errors.Is(err, ErrNotAuthor):
		return 403, "only the author may modify this comment"
	case errors.Is(err, ErrEditWindowClosed):
		return 409, fmt.Sprintf("comments can only be edited within %s of posting", EditWindow)
	case errors.Is(err, ErrNestingTooDeep):
		return 422, "replies cannot be nested further"
	case errors.Is(err, ErrEmptyBody):
		return 422, "the comment is empty"
	case errors.Is(err, ErrBodyTooLong):
		return 422, fmt.Sprintf("comments are limited to %d characters", MaxBodyLength)
	case errors.Is(err, ErrBadCursor):
		return 400, "malformed pagination cursor"
	default:
		return 500, "internal error"
	}
}

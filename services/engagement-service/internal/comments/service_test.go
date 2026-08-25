package comments

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

var base = time.Date(2026, 8, 24, 12, 0, 0, 0, time.UTC)

type fakeCounters struct{ delta int64 }

func (f *fakeCounters) IncrementComments(_ context.Context, _ string, delta int64) error {
	f.delta += delta
	return nil
}

func newService() (*Service, *Memory, *fakeCounters, *time.Time) {
	repo := NewMemory()
	counters := &fakeCounters{}
	clock := base
	svc := NewService(repo, Options{Counters: counters, Now: func() time.Time { return clock }})
	return svc, repo, counters, &clock
}

func post(t *testing.T, svc *Service, video, author, body string) *Comment {
	t.Helper()
	c, err := svc.Create(context.Background(), CreateRequest{
		VideoID: video, AuthorID: author, Body: body,
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	return c
}

func TestCreateTopLevelComment(t *testing.T) {
	svc, _, counters, _ := newService()

	c := post(t, svc, "video-1", "user-1", "  Nice video  ")

	if c.Body != "Nice video" {
		t.Errorf("body should be normalised, got %q", c.Body)
	}
	if c.IsReply() {
		t.Error("expected a top-level comment")
	}
	if counters.delta != 1 {
		t.Errorf("comment counter delta: got %d, want 1", counters.delta)
	}
}

func TestCreateRejectsEmptyBody(t *testing.T) {
	svc, _, _, _ := newService()

	_, err := svc.Create(context.Background(), CreateRequest{
		VideoID: "video-1", AuthorID: "user-1", Body: "   \n\n  ",
	})
	if !errors.Is(err, ErrEmptyBody) {
		t.Fatalf("expected ErrEmptyBody, got %v", err)
	}
}

func TestCreateReplyBumpsParentCount(t *testing.T) {
	svc, repo, _, _ := newService()
	parent := post(t, svc, "video-1", "user-1", "top level")

	if _, err := svc.Create(context.Background(), CreateRequest{
		VideoID: "video-1", AuthorID: "user-2", ParentID: parent.CommentID, Body: "a reply",
	}); err != nil {
		t.Fatalf("reply: %v", err)
	}

	updated, _ := repo.Get(context.Background(), parent.CommentID)
	if updated.ReplyCount != 1 {
		t.Errorf("parent reply count: got %d, want 1", updated.ReplyCount)
	}
}

// Depth is capped at one: arbitrary nesting is unreadable on a phone and turns
// the read into a recursive query.
func TestRepliesCannotNestFurther(t *testing.T) {
	svc, _, _, _ := newService()
	parent := post(t, svc, "video-1", "user-1", "top level")

	reply, err := svc.Create(context.Background(), CreateRequest{
		VideoID: "video-1", AuthorID: "user-2", ParentID: parent.CommentID, Body: "reply",
	})
	if err != nil {
		t.Fatalf("reply: %v", err)
	}

	_, err = svc.Create(context.Background(), CreateRequest{
		VideoID: "video-1", AuthorID: "user-3", ParentID: reply.CommentID, Body: "reply to reply",
	})
	if !errors.Is(err, ErrNestingTooDeep) {
		t.Fatalf("expected ErrNestingTooDeep, got %v", err)
	}
}

func TestReplyToMissingParentIsRejected(t *testing.T) {
	svc, _, _, _ := newService()

	_, err := svc.Create(context.Background(), CreateRequest{
		VideoID: "video-1", AuthorID: "user-1", ParentID: "does-not-exist", Body: "hi",
	})
	if !errors.Is(err, ErrParentNotFound) {
		t.Fatalf("expected ErrParentNotFound, got %v", err)
	}
}

// A reply must belong to the same video as its parent, or a comment thread
// could be grafted onto an unrelated video.
func TestReplyMustMatchParentVideo(t *testing.T) {
	svc, _, _, _ := newService()
	parent := post(t, svc, "video-1", "user-1", "top level")

	_, err := svc.Create(context.Background(), CreateRequest{
		VideoID: "video-2", AuthorID: "user-2", ParentID: parent.CommentID, Body: "reply",
	})
	if !errors.Is(err, ErrParentNotFound) {
		t.Fatalf("expected ErrParentNotFound, got %v", err)
	}
}

func TestEditWithinWindow(t *testing.T) {
	svc, _, _, clock := newService()
	c := post(t, svc, "video-1", "user-1", "original")

	*clock = base.Add(5 * time.Minute)
	edited, err := svc.Edit(context.Background(), c.CommentID, "user-1", "revised")
	if err != nil {
		t.Fatalf("edit: %v", err)
	}
	if edited.Body != "revised" || edited.EditedAt == nil {
		t.Fatalf("expected an edited comment, got %+v", edited)
	}
}

func TestEditRejectedAfterWindow(t *testing.T) {
	svc, _, _, clock := newService()
	c := post(t, svc, "video-1", "user-1", "original")

	*clock = base.Add(EditWindow + time.Minute)
	if _, err := svc.Edit(context.Background(), c.CommentID, "user-1", "revised"); !errors.Is(err, ErrEditWindowClosed) {
		t.Fatalf("expected ErrEditWindowClosed, got %v", err)
	}
}

func TestEditRejectedForNonAuthor(t *testing.T) {
	svc, _, _, _ := newService()
	c := post(t, svc, "video-1", "user-1", "original")

	if _, err := svc.Edit(context.Background(), c.CommentID, "user-2", "hacked"); !errors.Is(err, ErrNotAuthor) {
		t.Fatalf("expected ErrNotAuthor, got %v", err)
	}
}

func TestDeleteByAuthorAndModerator(t *testing.T) {
	svc, _, counters, _ := newService()

	own := post(t, svc, "video-1", "user-1", "mine")
	if err := svc.Delete(context.Background(), own.CommentID, "user-1", false); err != nil {
		t.Fatalf("author delete: %v", err)
	}

	theirs := post(t, svc, "video-1", "user-2", "theirs")
	if err := svc.Delete(context.Background(), theirs.CommentID, "user-1", false); !errors.Is(err, ErrNotAuthor) {
		t.Fatalf("expected ErrNotAuthor, got %v", err)
	}
	if err := svc.Delete(context.Background(), theirs.CommentID, "mod-1", true); err != nil {
		t.Fatalf("moderator delete: %v", err)
	}

	// Two created, two deleted.
	if counters.delta != 0 {
		t.Errorf("counter should net to zero, got %d", counters.delta)
	}
}

func TestDeleteIsIdempotent(t *testing.T) {
	svc, _, counters, _ := newService()
	c := post(t, svc, "video-1", "user-1", "mine")

	for i := 0; i < 3; i++ {
		if err := svc.Delete(context.Background(), c.CommentID, "user-1", false); err != nil {
			t.Fatalf("delete %d: %v", i, err)
		}
	}
	// A repeated delete must not keep decrementing the counter negative.
	if counters.delta != 0 {
		t.Errorf("counter should net to zero, got %d", counters.delta)
	}
}

func TestListIsNewestFirstAndPages(t *testing.T) {
	svc, _, _, clock := newService()

	for i := 0; i < 5; i++ {
		*clock = base.Add(time.Duration(i) * time.Minute)
		post(t, svc, "video-1", "user-1", string(rune('a'+i)))
	}

	page1, err := svc.List(context.Background(), "video-1", "user-1", 2, "")
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(page1.Items) != 2 {
		t.Fatalf("expected 2 items, got %d", len(page1.Items))
	}
	if page1.Items[0].Body != "e" {
		t.Errorf("newest first: got %q, want %q", page1.Items[0].Body, "e")
	}
	if page1.NextCursor == "" {
		t.Fatal("expected a cursor")
	}

	page2, err := svc.List(context.Background(), "video-1", "user-1", 2, page1.NextCursor)
	if err != nil {
		t.Fatalf("list page 2: %v", err)
	}
	for _, a := range page1.Items {
		for _, b := range page2.Items {
			if a.CommentID == b.CommentID {
				t.Fatalf("pages overlap on %q", a.Body)
			}
		}
	}
}

// Replies read forwards; a conversation in reverse is nonsense.
func TestRepliesAreOldestFirst(t *testing.T) {
	svc, _, _, clock := newService()
	parent := post(t, svc, "video-1", "user-1", "top")

	for i := 0; i < 3; i++ {
		*clock = base.Add(time.Duration(i+1) * time.Minute)
		if _, err := svc.Create(context.Background(), CreateRequest{
			VideoID: "video-1", AuthorID: "user-2",
			ParentID: parent.CommentID, Body: string(rune('a' + i)),
		}); err != nil {
			t.Fatalf("reply %d: %v", i, err)
		}
	}

	page, err := svc.ListReplies(context.Background(), parent.CommentID, "user-1", 10, "")
	if err != nil {
		t.Fatalf("list replies: %v", err)
	}
	if len(page.Items) != 3 {
		t.Fatalf("expected 3 replies, got %d", len(page.Items))
	}
	if page.Items[0].Body != "a" {
		t.Errorf("oldest first: got %q, want %q", page.Items[0].Body, "a")
	}
}

func TestHeldCommentVisibleOnlyToAuthor(t *testing.T) {
	svc, repo, _, _ := newService()
	c := post(t, svc, "video-1", "user-1", "borderline")

	stored, _ := repo.Get(context.Background(), c.CommentID)
	stored.Status = StatusHeld
	repo.comments[c.CommentID] = stored

	authorView, _ := svc.List(context.Background(), "video-1", "user-1", 10, "")
	if len(authorView.Items) != 1 {
		t.Error("the author should still see their held comment")
	}

	otherView, _ := svc.List(context.Background(), "video-1", "user-2", 10, "")
	if len(otherView.Items) != 0 {
		t.Error("a held comment must not be visible to others")
	}
}

func TestMalformedCursorIsReported(t *testing.T) {
	svc, _, _, _ := newService()

	// Silently restarting from page one looks to the user like the list jumped.
	if _, err := svc.List(context.Background(), "video-1", "user-1", 10, "!!!not-base64!!!"); !errors.Is(err, ErrBadCursor) {
		t.Fatalf("expected ErrBadCursor, got %v", err)
	}
}

func TestListLimitIsClamped(t *testing.T) {
	svc, _, _, clock := newService()
	for i := 0; i < 120; i++ {
		*clock = base.Add(time.Duration(i) * time.Second)
		post(t, svc, "video-1", "user-1", "x")
	}

	page, err := svc.List(context.Background(), "video-1", "user-1", 100000, "")
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(page.Items) > 100 {
		t.Fatalf("limit should clamp to 100, got %d", len(page.Items))
	}
}

func TestBodyLimitIsEnforced(t *testing.T) {
	svc, _, _, _ := newService()

	_, err := svc.Create(context.Background(), CreateRequest{
		VideoID: "video-1", AuthorID: "user-1",
		Body: strings.Repeat("a", MaxBodyLength+1),
	})
	if !errors.Is(err, ErrBodyTooLong) {
		t.Fatalf("expected ErrBodyTooLong, got %v", err)
	}
}

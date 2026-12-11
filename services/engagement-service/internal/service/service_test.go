package service

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/ahmedselimmansor-ctrl/video-platform/services/engagement-service/internal/domain"
	"github.com/ahmedselimmansor-ctrl/video-platform/services/engagement-service/internal/store"
)

func newService() (*Service, *store.Memory) {
	st := store.NewMemory()
	return New(st, Options{}), st
}

func view(eventID string, watchMS int64) domain.ViewEvent {
	return domain.ViewEvent{
		EventID:    eventID,
		VideoID:    "video-1",
		UserID:     "user-1",
		SessionID:  "sess-1",
		WatchMS:    watchMS,
		OccurredAt: time.Date(2026, 8, 24, 12, 0, 0, 0, time.UTC),
	}
}

func TestRecordViewIncrementsCounter(t *testing.T) {
	svc, _ := newService()
	ctx := context.Background()

	counted, err := svc.RecordView(ctx, view("e1", 10_000))
	if err != nil {
		t.Fatalf("record view: %v", err)
	}
	if !counted {
		t.Fatal("a 10s watch should count as a view")
	}

	c, _ := svc.GetCounters(ctx, "video-1")
	if c.ViewCount != 1 {
		t.Fatalf("view count: got %d, want 1", c.ViewCount)
	}
}

// This is the whole reason event IDs exist: Pub/Sub is at-least-once.
func TestRecordViewIsIdempotentAcrossRedelivery(t *testing.T) {
	svc, _ := newService()
	ctx := context.Background()

	for i := 0; i < 5; i++ {
		if _, err := svc.RecordView(ctx, view("same-event", 10_000)); err != nil {
			t.Fatalf("delivery %d: %v", i, err)
		}
	}

	c, _ := svc.GetCounters(ctx, "video-1")
	if c.ViewCount != 1 {
		t.Fatalf("five redeliveries of one event should count once, got %d", c.ViewCount)
	}
}

// Concurrent redelivery is the case a read-then-write dedup check gets wrong.
func TestRecordViewDedupIsAtomicUnderConcurrency(t *testing.T) {
	svc, _ := newService()
	ctx := context.Background()

	var wg sync.WaitGroup
	wg.Add(16)
	for i := 0; i < 16; i++ {
		go func() {
			defer wg.Done()
			_, _ = svc.RecordView(ctx, view("racy-event", 10_000))
		}()
	}
	wg.Wait()

	c, _ := svc.GetCounters(ctx, "video-1")
	if c.ViewCount != 1 {
		t.Fatalf("concurrent deliveries of one event should count once, got %d", c.ViewCount)
	}
}

func TestShortPlaysDoNotCountAsViews(t *testing.T) {
	svc, st := newService()
	ctx := context.Background()

	counted, err := svc.RecordView(ctx, view("e-scrub", 1_200))
	if err != nil {
		t.Fatalf("record view: %v", err)
	}
	if counted {
		t.Error("a 1.2s scrub should not count as a view")
	}

	c, _ := svc.GetCounters(ctx, "video-1")
	if c.ViewCount != 0 {
		t.Errorf("view count: got %d, want 0", c.ViewCount)
	}
	// It should still be recorded as quality signal, though.
	if n := st.SampleCount("video-1", view("", 0).OccurredAt); n != 1 {
		t.Errorf("short plays should still produce a time-series sample, got %d", n)
	}
}

func TestRecordViewRejectsEventWithoutID(t *testing.T) {
	svc, _ := newService()
	ev := view("", 10_000)
	if _, err := svc.RecordView(context.Background(), ev); err != domain.ErrMissingEventID {
		t.Fatalf("expected ErrMissingEventID, got %v", err)
	}
}

func TestSetReactionMovesCountBetweenBuckets(t *testing.T) {
	svc, _ := newService()
	ctx := context.Background()

	c, err := svc.SetReaction(ctx, "user-1", "video-1", domain.ReactionLike)
	if err != nil {
		t.Fatalf("like: %v", err)
	}
	if c.LikeCount != 1 || c.DislikeCount != 0 {
		t.Fatalf("after like: likes=%d dislikes=%d", c.LikeCount, c.DislikeCount)
	}

	// Switching must move the count, not inflate both.
	c, err = svc.SetReaction(ctx, "user-1", "video-1", domain.ReactionDislike)
	if err != nil {
		t.Fatalf("dislike: %v", err)
	}
	if c.LikeCount != 0 || c.DislikeCount != 1 {
		t.Fatalf("after switch: likes=%d dislikes=%d, want 0/1", c.LikeCount, c.DislikeCount)
	}

	c, err = svc.SetReaction(ctx, "user-1", "video-1", domain.ReactionNone)
	if err != nil {
		t.Fatalf("clear: %v", err)
	}
	if c.LikeCount != 0 || c.DislikeCount != 0 {
		t.Fatalf("after clear: likes=%d dislikes=%d, want 0/0", c.LikeCount, c.DislikeCount)
	}
}

// Set membership is what makes this safe to replay; a naive +1 would not be.
func TestSetReactionIsIdempotent(t *testing.T) {
	svc, _ := newService()
	ctx := context.Background()

	for i := 0; i < 5; i++ {
		if _, err := svc.SetReaction(ctx, "user-1", "video-1", domain.ReactionLike); err != nil {
			t.Fatalf("attempt %d: %v", i, err)
		}
	}
	c, _ := svc.GetCounters(ctx, "video-1")
	if c.LikeCount != 1 {
		t.Fatalf("five identical likes should count once, got %d", c.LikeCount)
	}
}

func TestReactionsFromDifferentUsersAccumulate(t *testing.T) {
	svc, _ := newService()
	ctx := context.Background()

	for _, u := range []string{"user-1", "user-2", "user-3"} {
		if _, err := svc.SetReaction(ctx, u, "video-1", domain.ReactionLike); err != nil {
			t.Fatalf("%s: %v", u, err)
		}
	}
	c, _ := svc.GetCounters(ctx, "video-1")
	if c.LikeCount != 3 {
		t.Fatalf("like count: got %d, want 3", c.LikeCount)
	}
}

// Withdrawing a reaction that was never applied must not drive a counter
// negative — a negative like count is always visible and always wrong.
func TestCountersNeverGoNegative(t *testing.T) {
	svc, _ := newService()
	ctx := context.Background()

	if _, err := svc.SetReaction(ctx, "user-1", "video-1", domain.ReactionNone); err != nil {
		t.Fatalf("clear: %v", err)
	}
	c, _ := svc.GetCounters(ctx, "video-1")
	if c.LikeCount < 0 || c.DislikeCount < 0 {
		t.Fatalf("counters went negative: likes=%d dislikes=%d", c.LikeCount, c.DislikeCount)
	}
}

func TestSaveProgressClampsAndDetectsCompletion(t *testing.T) {
	svc, _ := newService()
	ctx := context.Background()

	p, err := svc.SaveProgress(ctx, "user-1", "video-1", 95_000, 100_000)
	if err != nil {
		t.Fatalf("save: %v", err)
	}
	if !p.Completed {
		t.Error("95% watched should be marked complete")
	}

	// A position past the end is a client bug; clamp rather than store it.
	p, err = svc.SaveProgress(ctx, "user-1", "video-2", 500_000, 100_000)
	if err != nil {
		t.Fatalf("save: %v", err)
	}
	if p.PositionMS != 100_000 {
		t.Errorf("position should be clamped to the duration, got %d", p.PositionMS)
	}

	p, err = svc.SaveProgress(ctx, "user-1", "video-3", -50, 100_000)
	if err != nil {
		t.Fatalf("save: %v", err)
	}
	if p.PositionMS != 0 {
		t.Errorf("negative position should clamp to 0, got %d", p.PositionMS)
	}
}

// An unwatched video is position zero, not an error — the watch page asks for
// progress on every load and must not have to special-case a 404.
func TestGetProgressForUnwatchedVideo(t *testing.T) {
	svc, _ := newService()

	p, err := svc.GetProgress(context.Background(), "user-1", "never-watched")
	if err != nil {
		t.Fatalf("unwatched video should not error: %v", err)
	}
	if p.PositionMS != 0 || p.Completed {
		t.Errorf("expected a zero-value progress, got %+v", p)
	}
}

func TestListHistoryIsNewestFirstAndPages(t *testing.T) {
	st := store.NewMemory()
	base := time.Date(2026, 8, 24, 12, 0, 0, 0, time.UTC)
	clock := base
	svc := New(st, Options{Now: func() time.Time { return clock }})
	ctx := context.Background()

	for i := 0; i < 5; i++ {
		clock = base.Add(time.Duration(i) * time.Minute)
		if _, err := svc.SaveProgress(ctx, "user-1", videoIDFor(i), 1000, 100_000); err != nil {
			t.Fatalf("save %d: %v", i, err)
		}
	}

	page1, cursor, err := svc.ListHistory(ctx, "user-1", 2, "")
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(page1) != 2 {
		t.Fatalf("expected 2 items, got %d", len(page1))
	}
	if page1[0].VideoID != videoIDFor(4) {
		t.Errorf("newest first: got %s, want %s", page1[0].VideoID, videoIDFor(4))
	}
	if cursor == "" {
		t.Fatal("expected a cursor for the next page")
	}

	page2, _, err := svc.ListHistory(ctx, "user-1", 2, cursor)
	if err != nil {
		t.Fatalf("list page 2: %v", err)
	}
	if len(page2) != 2 {
		t.Fatalf("expected 2 items on page 2, got %d", len(page2))
	}
	// Pages must not overlap.
	if page2[0].VideoID == page1[1].VideoID {
		t.Error("page 2 repeated the last item of page 1")
	}
}

func TestBatchGetCountersRejectsOversizedBatch(t *testing.T) {
	svc, _ := newService()
	ids := make([]string, 101)
	for i := range ids {
		ids[i] = videoIDFor(i)
	}
	// Silently truncating would render a page with missing counters and no
	// signal that anything was dropped.
	if _, err := svc.BatchGetCounters(context.Background(), ids); err == nil {
		t.Fatal("expected an oversized batch to be rejected")
	}
}

func videoIDFor(i int) string {
	return "video-" + string(rune('a'+i%26)) + string(rune('0'+i/26))
}

// fakeAnalytics records what the service handed to the reporting stream.
type fakeAnalytics struct {
	mu     sync.Mutex
	events []domain.ViewEvent
}

func (f *fakeAnalytics) PublishView(_ context.Context, ev domain.ViewEvent) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.events = append(f.events, ev)
}

func (f *fakeAnalytics) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.events)
}

// Short plays are the ones worth measuring. A viewer who bailed after two
// seconds is the signal that something is wrong with the video or the delivery,
// so the beacon has to reach the analytics stream even though it never touches
// the view counter.
func TestShortPlaysAreStillReportedToAnalytics(t *testing.T) {
	analytics := &fakeAnalytics{}
	svc := New(store.NewMemory(), Options{Analytics: analytics})
	ctx := context.Background()

	counted, err := svc.RecordView(ctx, view("e1", 2_000))
	if err != nil {
		t.Fatalf("record view: %v", err)
	}
	if counted {
		t.Fatal("a 2s watch must not count as a view")
	}
	if got := analytics.count(); got != 1 {
		t.Fatalf("analytics events: got %d, want 1", got)
	}
}

// Dedup runs before the publish, so a redelivered beacon must not inflate the
// reporting stream any more than it inflates the counter. Getting this backwards
// would double-count watch time in every dashboard while the view count stayed
// correct — the kind of discrepancy that gets blamed on the dashboard.
func TestRedeliveredViewIsReportedOnlyOnce(t *testing.T) {
	analytics := &fakeAnalytics{}
	svc := New(store.NewMemory(), Options{Analytics: analytics})
	ctx := context.Background()

	for range 3 {
		if _, err := svc.RecordView(ctx, view("e1", 10_000)); err != nil {
			t.Fatalf("record view: %v", err)
		}
	}

	if got := analytics.count(); got != 1 {
		t.Fatalf("analytics events after 3 redeliveries: got %d, want 1", got)
	}
}

// The publisher is optional, and a nil one must be a no-op rather than a panic
// on the hottest write path in the service.
func TestRecordViewWorksWithoutAnalytics(t *testing.T) {
	svc, _ := newService()

	if _, err := svc.RecordView(context.Background(), view("e1", 10_000)); err != nil {
		t.Fatalf("record view without analytics: %v", err)
	}
}

type fakeReactions struct {
	calls    int
	current  domain.Reaction
	previous domain.Reaction
}

func (f *fakeReactions) PublishReaction(_ context.Context, _, _ string, current, previous domain.Reaction) {
	f.calls++
	f.current, f.previous = current, previous
}

func TestReactionIsAnnouncedWithWhatItReplaced(t *testing.T) {
	// The previous value is what lets a consumer tell a new like from a switch
	// away from dislike — the counters move differently in each case.
	reactions := &fakeReactions{}
	svc := New(store.NewMemory(), Options{Reactions: reactions})
	ctx := context.Background()

	if _, err := svc.SetReaction(ctx, "u1", "v1", domain.ReactionDislike); err != nil {
		t.Fatalf("set dislike: %v", err)
	}
	if _, err := svc.SetReaction(ctx, "u1", "v1", domain.ReactionLike); err != nil {
		t.Fatalf("set like: %v", err)
	}

	if reactions.calls != 2 {
		t.Fatalf("publish calls: got %d, want 2", reactions.calls)
	}
	if reactions.current != domain.ReactionLike || reactions.previous != domain.ReactionDislike {
		t.Fatalf("announced %v replacing %v, want like replacing dislike",
			reactions.current, reactions.previous)
	}
}

// Reactions are set by an idempotent PUT that clients retry freely. Announcing
// per request rather than per change would notify a creator once per retry.
func TestRepeatedReactionIsAnnouncedOnce(t *testing.T) {
	reactions := &fakeReactions{}
	svc := New(store.NewMemory(), Options{Reactions: reactions})
	ctx := context.Background()

	for range 3 {
		if _, err := svc.SetReaction(ctx, "u1", "v1", domain.ReactionLike); err != nil {
			t.Fatalf("set reaction: %v", err)
		}
	}

	if reactions.calls != 1 {
		t.Fatalf("publish calls after 3 identical PUTs: got %d, want 1", reactions.calls)
	}
}

func TestSetReactionWorksWithoutAPublisher(t *testing.T) {
	svc, _ := newService()

	if _, err := svc.SetReaction(context.Background(), "u1", "v1", domain.ReactionLike); err != nil {
		t.Fatalf("set reaction without a publisher: %v", err)
	}
}

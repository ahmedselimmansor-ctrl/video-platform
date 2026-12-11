package service

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/ahmedselimmansor-ctrl/video-platform/services/feed-service/internal/fanout"
	"github.com/ahmedselimmansor-ctrl/video-platform/services/feed-service/internal/store"
)

var base = time.Date(2026, 8, 24, 12, 0, 0, 0, time.UTC)

func newService(t *testing.T, ranker Ranker) (*Service, *store.Memory) {
	t.Helper()
	st := store.NewMemory()
	f := fanout.New(st, st, fanout.Options{Threshold: 1000})
	return New(st, f, Options{Ranker: ranker, Now: func() time.Time { return base }}), st
}

func item(id string, ageMinutes int) fanout.Item {
	return fanout.Item{
		VideoID:     id,
		OwnerID:     "channel-1",
		Title:       id,
		PublishedAt: base.Add(-time.Duration(ageMinutes) * time.Minute),
	}
}

type failingRanker struct{ err error }

func (r *failingRanker) Rank(context.Context, string, []fanout.Item) ([]fanout.Item, error) {
	return nil, r.err
}

// reverseRanker proves the ranker's ordering is actually used.
type reverseRanker struct{}

func (reverseRanker) Rank(_ context.Context, _ string, in []fanout.Item) ([]fanout.Item, error) {
	out := make([]fanout.Item, len(in))
	for i, v := range in {
		out[len(in)-1-i] = v
	}
	return out, nil
}

func TestHomeFeedReturnsMaterialisedRows(t *testing.T) {
	svc, st := newService(t, nil)
	ctx := context.Background()

	_, _ = st.Subscribe(ctx, "user-1", "channel-1", "all")
	for i, id := range []string{"v1", "v2", "v3"} {
		if _, err := svc.FanOut(ctx, "channel-1", item(id, i*10)); err != nil {
			t.Fatalf("fan-out %s: %v", id, err)
		}
	}

	items, _, err := svc.HomeFeed(ctx, "user-1", 10, "")
	if err != nil {
		t.Fatalf("home feed: %v", err)
	}
	if len(items) != 3 {
		t.Fatalf("expected 3 items, got %d", len(items))
	}
	if items[0].VideoID != "v1" {
		t.Errorf("newest first: got %s, want v1", items[0].VideoID)
	}
}

// This is the property that makes the hybrid invisible to callers: a large
// channel's upload must still reach the feed even though no row was written.
func TestHomeFeedMergesLargeChannelUploads(t *testing.T) {
	st := store.NewMemory()
	f := fanout.New(st, st, fanout.Options{Threshold: 2}) // anything with 2+ subs is "celebrity"
	svc := New(st, f, Options{Now: func() time.Time { return base }})
	ctx := context.Background()

	_, _ = st.Subscribe(ctx, "user-1", "big-channel", "all")
	_, _ = st.Subscribe(ctx, "user-2", "big-channel", "all")

	res, err := svc.FanOut(ctx, "big-channel", fanout.Item{
		VideoID: "celeb-1", OwnerID: "big-channel", PublishedAt: base.Add(-5 * time.Minute),
	})
	if err != nil {
		t.Fatalf("fan-out: %v", err)
	}
	if !res.UsedReadFanout {
		t.Fatal("expected read fan-out for a channel over the threshold")
	}

	items, _, err := svc.HomeFeed(ctx, "user-1", 10, "")
	if err != nil {
		t.Fatalf("home feed: %v", err)
	}
	if len(items) != 1 || items[0].VideoID != "celeb-1" {
		t.Fatalf("expected the large-channel upload to be merged in, got %+v", items)
	}
}

// A video can legitimately appear from both paths when a channel crosses the
// threshold between the write and the read.
func TestHomeFeedDeduplicatesAcrossFanoutPaths(t *testing.T) {
	st := store.NewMemory()
	f := fanout.New(st, st, fanout.Options{Threshold: 1000})
	svc := New(st, f, Options{Now: func() time.Time { return base }})
	ctx := context.Background()

	_, _ = st.Subscribe(ctx, "user-1", "channel-1", "all")

	dup := item("v1", 5)
	if err := st.WriteBatch(ctx, []string{"user-1"}, dup); err != nil {
		t.Fatalf("write: %v", err)
	}
	if err := st.MarkCelebrityUpload(ctx, "channel-1", dup); err != nil {
		t.Fatalf("mark: %v", err)
	}

	items, _, err := svc.HomeFeed(ctx, "user-1", 10, "")
	if err != nil {
		t.Fatalf("home feed: %v", err)
	}
	if len(items) != 1 {
		t.Fatalf("expected the duplicate to be collapsed, got %d items", len(items))
	}
}

func TestHomeFeedUsesRankerOrdering(t *testing.T) {
	svc, st := newService(t, reverseRanker{})
	ctx := context.Background()

	_, _ = st.Subscribe(ctx, "user-1", "channel-1", "all")
	for i, id := range []string{"v1", "v2", "v3"} {
		_, _ = svc.FanOut(ctx, "channel-1", item(id, i*10))
	}

	items, _, err := svc.HomeFeed(ctx, "user-1", 10, "")
	if err != nil {
		t.Fatalf("home feed: %v", err)
	}
	// Chronological would be v1, v2, v3; the reverse ranker flips it.
	if items[0].VideoID != "v3" {
		t.Errorf("expected the ranker's order, got %s first", items[0].VideoID)
	}
}

// A feed is a suggestion. When the ranker is down the feed must still render,
// just chronologically.
func TestHomeFeedFallsBackToChronologicalWhenRankerFails(t *testing.T) {
	svc, st := newService(t, &failingRanker{err: errors.New("recommendation unavailable")})
	ctx := context.Background()

	_, _ = st.Subscribe(ctx, "user-1", "channel-1", "all")
	for i, id := range []string{"v1", "v2", "v3"} {
		_, _ = svc.FanOut(ctx, "channel-1", item(id, i*10))
	}

	items, _, err := svc.HomeFeed(ctx, "user-1", 10, "")
	if err != nil {
		t.Fatalf("a failing ranker must not fail the feed: %v", err)
	}
	if len(items) != 3 {
		t.Fatalf("expected 3 items, got %d", len(items))
	}
	if items[0].VideoID != "v1" {
		t.Errorf("expected chronological fallback, got %s first", items[0].VideoID)
	}
}

// Repeated ranker failures must open the breaker so we stop calling a
// dependency that is clearly down.
func TestRankerBreakerOpensAfterSustainedFailure(t *testing.T) {
	svc, st := newService(t, &failingRanker{err: errors.New("down")})
	ctx := context.Background()

	_, _ = st.Subscribe(ctx, "user-1", "channel-1", "all")
	_, _ = svc.FanOut(ctx, "channel-1", item("v1", 1))

	for i := 0; i < 20; i++ {
		if _, _, err := svc.HomeFeed(ctx, "user-1", 10, ""); err != nil {
			t.Fatalf("call %d: %v", i, err)
		}
	}
	if svc.breaker.State().String() == "closed" {
		t.Error("the breaker should have opened after sustained ranker failures")
	}
}

func TestSubscriptionFeedIsChronologicalEvenWithARanker(t *testing.T) {
	svc, st := newService(t, reverseRanker{})
	ctx := context.Background()

	_, _ = st.Subscribe(ctx, "user-1", "channel-1", "all")
	for i, id := range []string{"v1", "v2", "v3"} {
		_, _ = svc.FanOut(ctx, "channel-1", item(id, i*10))
	}

	items, _, err := svc.SubscriptionFeed(ctx, "user-1", 10, "")
	if err != nil {
		t.Fatalf("subscription feed: %v", err)
	}
	// The user explicitly asked for "everything, in order" — ranking it would
	// be answering a different question.
	if items[0].VideoID != "v1" {
		t.Errorf("expected strict chronological order, got %s first", items[0].VideoID)
	}
}

func TestHomeFeedPaginates(t *testing.T) {
	svc, st := newService(t, nil)
	ctx := context.Background()

	_, _ = st.Subscribe(ctx, "user-1", "channel-1", "all")
	for i := 0; i < 5; i++ {
		_, _ = svc.FanOut(ctx, "channel-1", item(string(rune('a'+i)), i))
	}

	page1, cursor, err := svc.HomeFeed(ctx, "user-1", 2, "")
	if err != nil {
		t.Fatalf("page 1: %v", err)
	}
	if len(page1) != 2 || cursor == "" {
		t.Fatalf("expected 2 items and a cursor, got %d items, cursor %q", len(page1), cursor)
	}

	page2, _, err := svc.HomeFeed(ctx, "user-1", 2, cursor)
	if err != nil {
		t.Fatalf("page 2: %v", err)
	}
	if len(page2) != 2 {
		t.Fatalf("expected 2 items on page 2, got %d", len(page2))
	}
	for _, a := range page1 {
		for _, b := range page2 {
			if a.VideoID == b.VideoID {
				t.Fatalf("pages overlap on %s", a.VideoID)
			}
		}
	}
}

func TestLimitIsClamped(t *testing.T) {
	svc, st := newService(t, nil)
	ctx := context.Background()
	_, _ = st.Subscribe(ctx, "user-1", "channel-1", "all")

	// An unbounded limit is a denial-of-service vector against our own store.
	for i := 0; i < 150; i++ {
		_, _ = svc.FanOut(ctx, "channel-1", item(string(rune('a'+i%26))+string(rune('0'+i/26)), i))
	}
	items, _, err := svc.HomeFeed(ctx, "user-1", 100000, "")
	if err != nil {
		t.Fatalf("home feed: %v", err)
	}
	if len(items) > 100 {
		t.Fatalf("limit should be clamped to 100, got %d", len(items))
	}
}

func TestSelfSubscriptionRejected(t *testing.T) {
	svc, _ := newService(t, nil)
	if _, err := svc.Subscribe(context.Background(), "channel-1", "channel-1", "all"); err == nil {
		t.Fatal("a channel subscribing to itself should be rejected")
	}
}

func TestUnsubscribeRemovesFromFutureFanout(t *testing.T) {
	svc, st := newService(t, nil)
	ctx := context.Background()

	_, _ = svc.Subscribe(ctx, "user-1", "channel-1", "all")
	_, _ = svc.Subscribe(ctx, "user-2", "channel-1", "all")
	if _, err := svc.Unsubscribe(ctx, "user-1", "channel-1"); err != nil {
		t.Fatalf("unsubscribe: %v", err)
	}

	if _, err := svc.FanOut(ctx, "channel-1", item("v1", 1)); err != nil {
		t.Fatalf("fan-out: %v", err)
	}

	items, _, _ := svc.HomeFeed(ctx, "user-1", 10, "")
	if len(items) != 0 {
		t.Errorf("an unsubscribed user should not receive new uploads, got %d", len(items))
	}
	items, _, _ = svc.HomeFeed(ctx, "user-2", 10, "")
	if len(items) != 1 {
		t.Errorf("a still-subscribed user should receive the upload, got %d", len(items))
	}
	_ = st
}

type fakeEvents struct {
	subscriber, channel, notify string
	calls                       int
}

func (f *fakeEvents) PublishSubscribed(_ context.Context, subscriberID, channelID, notify string) {
	f.calls++
	f.subscriber, f.channel, f.notify = subscriberID, channelID, notify
}

// notification-service has consumed user.subscribed since it was written and
// nothing produced it, so "X subscribed to your channel" could never fire.
func TestSubscribeAnnouncesTheNewSubscriber(t *testing.T) {
	events := &fakeEvents{}
	svc := New(store.NewMemory(), fanout.New(nil, nil, fanout.Options{}), Options{Events: events})

	if _, err := svc.Subscribe(context.Background(), "user-1", "channel-1", "all"); err != nil {
		t.Fatalf("subscribe: %v", err)
	}

	if events.calls != 1 {
		t.Fatalf("publish calls: got %d, want 1", events.calls)
	}
	if events.channel != "channel-1" || events.subscriber != "user-1" || events.notify != "all" {
		t.Fatalf("published %+v, want subscriber user-1 on channel-1 with notify=all", events)
	}
}

// Announcing a subscription the graph does not have would notify a creator
// about a subscriber they never gained.
func TestSelfSubscribeIsNotAnnounced(t *testing.T) {
	events := &fakeEvents{}
	svc := New(store.NewMemory(), fanout.New(nil, nil, fanout.Options{}), Options{Events: events})

	if _, err := svc.Subscribe(context.Background(), "user-1", "user-1", "all"); err == nil {
		t.Fatal("expected self-subscription to be rejected")
	}
	if events.calls != 0 {
		t.Fatal("a rejected subscribe must not be announced")
	}
}

// The publisher is optional; a nil one is the local and test configuration and
// must be a no-op rather than a panic on a user-facing write.
func TestSubscribeWorksWithoutAPublisher(t *testing.T) {
	svc := New(store.NewMemory(), fanout.New(nil, nil, fanout.Options{}), Options{})

	if _, err := svc.Subscribe(context.Background(), "user-1", "channel-1", "all"); err != nil {
		t.Fatalf("subscribe without a publisher: %v", err)
	}
}

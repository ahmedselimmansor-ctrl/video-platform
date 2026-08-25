package fanout

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"
)

type fakeSubs struct {
	count int64
	// enumErr is returned partway through enumeration when set.
	enumErr error
}

func (f *fakeSubs) CountSubscribers(context.Context, string) (int64, error) {
	return f.count, nil
}

func (f *fakeSubs) EachSubscriberBatch(ctx context.Context, _ string, batchSize int, fn func([]string) error) error {
	// Reuse one backing array deliberately: a writer that keeps the slice
	// without copying will corrupt its own data, and this catches that.
	buf := make([]string, 0, batchSize)
	for i := int64(0); i < f.count; i++ {
		buf = append(buf, fmt.Sprintf("user-%d", i))
		if len(buf) == batchSize {
			if err := fn(buf); err != nil {
				return err
			}
			if f.enumErr != nil && i > f.count/2 {
				return f.enumErr
			}
			buf = buf[:0]
		}
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	if len(buf) > 0 {
		return fn(buf)
	}
	return nil
}

type fakeWriter struct {
	mu          sync.Mutex
	written     map[string]Item
	celebrity   map[string]Item
	failAfter   int
	batchCount  int
	maxInFlight int
	inFlight    int
}

func newFakeWriter() *fakeWriter {
	return &fakeWriter{written: map[string]Item{}, celebrity: map[string]Item{}, failAfter: -1}
}

func (f *fakeWriter) WriteBatch(ctx context.Context, userIDs []string, item Item) error {
	f.mu.Lock()
	f.inFlight++
	if f.inFlight > f.maxInFlight {
		f.maxInFlight = f.inFlight
	}
	f.batchCount++
	shouldFail := f.failAfter >= 0 && f.batchCount > f.failAfter
	f.mu.Unlock()

	// Let concurrency actually overlap so the semaphore is exercised.
	time.Sleep(time.Millisecond)

	f.mu.Lock()
	defer f.mu.Unlock()
	f.inFlight--
	if shouldFail {
		return errors.New("datastore unavailable")
	}
	for _, id := range userIDs {
		f.written[id] = item
	}
	return nil
}

func (f *fakeWriter) MarkCelebrityUpload(_ context.Context, channelID string, item Item) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.celebrity[channelID] = item
	return nil
}

func (f *fakeWriter) writtenCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.written)
}

func testItem() Item {
	return Item{
		VideoID:     "video-1",
		OwnerID:     "channel-1",
		Title:       "A new upload",
		PublishedAt: time.Date(2026, 8, 24, 12, 0, 0, 0, time.UTC),
		Reason:      "subscription",
	}
}

func TestSmallChannelUsesWriteFanout(t *testing.T) {
	subs := &fakeSubs{count: 1200}
	w := newFakeWriter()
	f := New(subs, w, Options{Threshold: 100_000})

	res, err := f.FanOut(context.Background(), "channel-1", testItem())
	if err != nil {
		t.Fatalf("fan-out: %v", err)
	}
	if res.UsedReadFanout {
		t.Error("a 1200-subscriber channel should use write fan-out")
	}
	if res.SubscribersWritten != 1200 {
		t.Errorf("written: got %d, want 1200", res.SubscribersWritten)
	}
	if w.writtenCount() != 1200 {
		t.Errorf("distinct subscribers written: got %d, want 1200", w.writtenCount())
	}
}

// The whole point of the hybrid: one upload must not become millions of writes.
func TestLargeChannelSwitchesToReadFanout(t *testing.T) {
	subs := &fakeSubs{count: 5_000_000}
	w := newFakeWriter()
	f := New(subs, w, Options{Threshold: 100_000})

	res, err := f.FanOut(context.Background(), "channel-1", testItem())
	if err != nil {
		t.Fatalf("fan-out: %v", err)
	}
	if !res.UsedReadFanout {
		t.Fatal("a 5M-subscriber channel must use read fan-out")
	}
	if res.SubscribersWritten != 0 {
		t.Errorf("read fan-out should write no subscriber rows, got %d", res.SubscribersWritten)
	}
	if w.writtenCount() != 0 {
		t.Errorf("no feed rows should be written, got %d", w.writtenCount())
	}
	if _, ok := w.celebrity["channel-1"]; !ok {
		t.Error("the upload should be recorded against the channel for read-time merge")
	}
}

func TestThresholdIsInclusive(t *testing.T) {
	// Exactly at the threshold should already be read fan-out, so the boundary
	// is not a surprise when a channel crosses it.
	subs := &fakeSubs{count: 100_000}
	f := New(subs, newFakeWriter(), Options{Threshold: 100_000})

	strategy, _, err := f.Strategy(context.Background(), "channel-1")
	if err != nil {
		t.Fatalf("strategy: %v", err)
	}
	if strategy != "read" {
		t.Errorf("at the threshold: got %q, want read", strategy)
	}

	subs.count = 99_999
	strategy, _, _ = f.Strategy(context.Background(), "channel-1")
	if strategy != "write" {
		t.Errorf("just below the threshold: got %q, want write", strategy)
	}
}

func TestFanOutRespectsConcurrencyLimit(t *testing.T) {
	subs := &fakeSubs{count: 10_000}
	w := newFakeWriter()
	f := New(subs, w, Options{Threshold: 100_000, Concurrency: 4})

	if _, err := f.FanOut(context.Background(), "channel-1", testItem()); err != nil {
		t.Fatalf("fan-out: %v", err)
	}

	w.mu.Lock()
	defer w.mu.Unlock()
	// Unbounded parallelism here would let one upload saturate the datastore
	// and starve the read path.
	if w.maxInFlight > 4 {
		t.Fatalf("concurrency limit exceeded: %d batches in flight, limit 4", w.maxInFlight)
	}
	if w.maxInFlight < 2 {
		t.Fatalf("expected batches to overlap, max in flight was %d", w.maxInFlight)
	}
}

// A batch writer that keeps the slice without copying would see its data
// change underneath it. The fanner copies; this proves it.
func TestFanOutDoesNotAliasSubscriberBatches(t *testing.T) {
	subs := &fakeSubs{count: 2000}
	w := newFakeWriter()
	f := New(subs, w, Options{Threshold: 100_000, Concurrency: 8})

	if _, err := f.FanOut(context.Background(), "channel-1", testItem()); err != nil {
		t.Fatalf("fan-out: %v", err)
	}
	// All 2000 distinct users must be present. Aliasing shows up as duplicates
	// and a short count.
	if got := w.writtenCount(); got != 2000 {
		t.Fatalf("expected 2000 distinct subscribers, got %d — batches were aliased", got)
	}
}

// Partial fan-out must be reported, not swallowed: some subscribers have the
// item and some do not, and the caller needs to know to retry.
func TestPartialFanOutReturnsErrorWithProgress(t *testing.T) {
	subs := &fakeSubs{count: 5000}
	w := newFakeWriter()
	w.failAfter = 2 // fail from the third batch onwards
	f := New(subs, w, Options{Threshold: 100_000, Concurrency: 2})

	res, err := f.FanOut(context.Background(), "channel-1", testItem())
	if err == nil {
		t.Fatal("expected an error when batches fail")
	}
	if res.SubscribersWritten == 0 {
		t.Error("the number of subscribers actually written should be reported")
	}
	if res.SubscribersWritten >= 5000 {
		t.Error("a failed fan-out should not report full completion")
	}
}

func TestFanOutIsCancellable(t *testing.T) {
	subs := &fakeSubs{count: 1_000_000}
	w := newFakeWriter()
	f := New(subs, w, Options{Threshold: 10_000_000, Concurrency: 4})

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()

	_, err := f.FanOut(ctx, "channel-1", testItem())
	if err == nil {
		t.Fatal("expected cancellation to surface as an error")
	}
	// And it must actually stop early rather than running to completion.
	if w.writtenCount() >= 1_000_000 {
		t.Error("cancellation did not stop the fan-out")
	}
}

func TestEmptyChannelIsNotAnError(t *testing.T) {
	f := New(&fakeSubs{count: 0}, newFakeWriter(), Options{Threshold: 100_000})

	res, err := f.FanOut(context.Background(), "channel-1", testItem())
	if err != nil {
		t.Fatalf("a channel with no subscribers should not error: %v", err)
	}
	if res.SubscribersWritten != 0 || res.UsedReadFanout {
		t.Errorf("unexpected result %+v", res)
	}
}

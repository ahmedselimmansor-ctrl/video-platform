package consumer

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/ahmedselimmansor-ctrl/video-platform/services/feed-service/internal/fanout"
)

type fakeFanner struct {
	calls []fanout.Item
	owner string
	err   error
}

func (f *fakeFanner) FanOut(_ context.Context, channelID string, item fanout.Item) (fanout.Result, error) {
	f.owner = channelID
	f.calls = append(f.calls, item)
	if f.err != nil {
		return fanout.Result{}, f.err
	}
	return fanout.Result{SubscribersWritten: 3}, nil
}

func newConsumer(f Fanner) *Consumer {
	return &Consumer{svc: f, logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
}

func event() PublishedEvent {
	return PublishedEvent{
		VideoID:      "v-1",
		OwnerID:      "u-1",
		Title:        "A video",
		ThumbnailURL: "https://cdn.example/t.jpg",
		DurationMS:   120_000,
		Visibility:   "public",
		PublishedAt:  "2026-08-25T10:00:00Z",
	}
}

func TestFanOutIsKeyedByOwner(t *testing.T) {
	// The channel being fanned out is the video's owner, not the video. Getting
	// this wrong writes into the wrong subscriber set entirely.
	f := &fakeFanner{}

	if err := newConsumer(f).handle(context.Background(), event()); err != nil {
		t.Fatalf("handle: %v", err)
	}
	if f.owner != "u-1" {
		t.Fatalf("fanned out to %q, want the owner u-1", f.owner)
	}
	if got := f.calls[0].VideoID; got != "v-1" {
		t.Fatalf("video id: got %q, want v-1", got)
	}
}

func TestPublishedAtIsTakenFromTheEvent(t *testing.T) {
	// Feed ordering is by publish time. Substituting arrival time would put a
	// redelivered item at the top of every subscriber's feed again.
	f := &fakeFanner{}

	if err := newConsumer(f).handle(context.Background(), event()); err != nil {
		t.Fatalf("handle: %v", err)
	}

	want := time.Date(2026, 8, 25, 10, 0, 0, 0, time.UTC)
	if !f.calls[0].PublishedAt.Equal(want) {
		t.Fatalf("published at: got %v, want %v", f.calls[0].PublishedAt, want)
	}
}

func TestUnparseableTimestampFallsBackInsteadOfFailing(t *testing.T) {
	// A clock problem upstream should cost ordering precision, not the fan-out.
	f := &fakeFanner{}
	ev := event()
	ev.PublishedAt = "not a timestamp"

	if err := newConsumer(f).handle(context.Background(), ev); err != nil {
		t.Fatalf("handle: %v", err)
	}
	if f.calls[0].PublishedAt.IsZero() {
		t.Fatal("expected a fallback timestamp, got the zero value")
	}
}

// The ack/nack split. An event missing identifiers can never succeed on retry,
// so it must be classified unprocessable and acked — nacking it would loop the
// same message forever and block the subscription behind it.
func TestMissingIdentifiersAreUnprocessable(t *testing.T) {
	for _, tc := range []struct {
		name string
		mut  func(*PublishedEvent)
	}{
		{"no video id", func(e *PublishedEvent) { e.VideoID = "" }},
		{"no owner id", func(e *PublishedEvent) { e.OwnerID = "" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeFanner{}
			ev := event()
			tc.mut(&ev)

			err := newConsumer(f).handle(context.Background(), ev)
			if !errors.Is(err, errUnprocessable) {
				t.Fatalf("got %v, want errUnprocessable so the message is acked", err)
			}
			if len(f.calls) != 0 {
				t.Fatal("fan-out should not have been attempted")
			}
		})
	}
}

// A store failure is transient and must NOT be classified unprocessable, or a
// database blip would silently discard the fan-out for that video.
func TestStoreFailureIsRetryable(t *testing.T) {
	f := &fakeFanner{err: errors.New("bigtable unavailable")}

	err := newConsumer(f).handle(context.Background(), event())
	if err == nil {
		t.Fatal("expected an error")
	}
	if errors.Is(err, errUnprocessable) {
		t.Fatal("a store failure must stay retryable, not be acked away")
	}
}

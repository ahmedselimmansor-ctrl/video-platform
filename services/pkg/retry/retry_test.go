package retry

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestDoSucceedsAfterTransientFailures(t *testing.T) {
	calls := 0
	err := Do(context.Background(), Policy{MaxAttempts: 5, Base: time.Millisecond, Cap: 5 * time.Millisecond},
		func(context.Context) error {
			calls++
			if calls < 3 {
				return errors.New("temporary blip")
			}
			return nil
		})
	if err != nil {
		t.Fatalf("expected success, got %v", err)
	}
	if calls != 3 {
		t.Fatalf("expected 3 calls, got %d", calls)
	}
}

func TestDoStopsOnPermanentError(t *testing.T) {
	sentinel := errors.New("invalid argument")
	calls := 0
	err := Do(context.Background(), Policy{MaxAttempts: 5, Base: time.Millisecond},
		func(context.Context) error {
			calls++
			return AsPermanent(sentinel)
		})
	if calls != 1 {
		t.Fatalf("permanent error must not be retried, got %d calls", calls)
	}
	if !errors.Is(err, sentinel) {
		t.Fatalf("expected the original error to surface, got %v", err)
	}
}

func TestDoExhaustsAttempts(t *testing.T) {
	calls := 0
	err := Do(context.Background(), Policy{MaxAttempts: 4, Base: time.Millisecond, Cap: 2 * time.Millisecond},
		func(context.Context) error {
			calls++
			return errors.New("still down")
		})
	if err == nil {
		t.Fatal("expected an error after exhausting attempts")
	}
	if calls != 4 {
		t.Fatalf("expected exactly MaxAttempts calls, got %d", calls)
	}
}

func TestDoRespectsCancelledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	calls := 0
	go func() {
		time.Sleep(10 * time.Millisecond)
		cancel()
	}()
	err := Do(ctx, Policy{MaxAttempts: 100, Base: 20 * time.Millisecond, Cap: time.Second},
		func(context.Context) error {
			calls++
			return errors.New("down")
		})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled in the chain, got %v", err)
	}
	if calls > 3 {
		t.Fatalf("cancellation should stop retries promptly, got %d calls", calls)
	}
}

// Full jitter means the delay is drawn from [0, capped) — never a fixed value,
// and never above the cap.
func TestBackoffIsJitteredAndCapped(t *testing.T) {
	p := Policy{MaxAttempts: 10, Base: 100 * time.Millisecond, Cap: time.Second}

	seen := map[time.Duration]bool{}
	for i := 0; i < 50; i++ {
		d := p.Backoff(3)
		if d < 0 || d > 800*time.Millisecond { // base*2^3 = 800ms, under the cap
			t.Fatalf("backoff %v outside [0, 800ms]", d)
		}
		seen[d] = true
	}
	if len(seen) < 10 {
		t.Fatalf("expected jittered delays, only saw %d distinct values", len(seen))
	}

	// A large attempt number must saturate at the cap rather than overflow.
	if d := p.Backoff(64); d > time.Second {
		t.Fatalf("backoff %v exceeded cap", d)
	}
}

func TestDoValueReturnsResult(t *testing.T) {
	got, err := DoValue(context.Background(), Policy{MaxAttempts: 3, Base: time.Millisecond},
		func(context.Context) (string, error) { return "ok", nil })
	if err != nil || got != "ok" {
		t.Fatalf("got (%q, %v), want (\"ok\", nil)", got, err)
	}
}

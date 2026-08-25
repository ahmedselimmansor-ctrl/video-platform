package breaker

import (
	"errors"
	"testing"
	"time"
)

func newTestBreaker(now *time.Time) *Breaker {
	return New(Config{
		Name:           "test",
		Window:         10,
		FailureRatio:   0.5,
		MinSamples:     4,
		OpenFor:        10 * time.Second,
		HalfOpenProbes: 1,
		Now:            func() time.Time { return *now },
	})
}

func TestClosedBreakerPassesCallsThrough(t *testing.T) {
	now := time.Now()
	b := newTestBreaker(&now)
	for i := 0; i < 20; i++ {
		if err := b.Do(func() error { return nil }); err != nil {
			t.Fatalf("call %d failed: %v", i, err)
		}
	}
	if b.State() != Closed {
		t.Fatalf("expected closed, got %s", b.State())
	}
}

func TestBreakerTripsOnFailureRatio(t *testing.T) {
	now := time.Now()
	b := newTestBreaker(&now)
	boom := errors.New("boom")

	for i := 0; i < 4; i++ {
		_ = b.Do(func() error { return boom })
	}
	if b.State() != Open {
		t.Fatalf("expected open after sustained failures, got %s", b.State())
	}

	// While open, the dependency must not be called at all.
	called := false
	err := b.Do(func() error { called = true; return nil })
	if !errors.Is(err, ErrOpen) {
		t.Fatalf("expected ErrOpen, got %v", err)
	}
	if called {
		t.Fatal("open breaker must not invoke the dependency")
	}
}

func TestBreakerDoesNotTripBelowMinSamples(t *testing.T) {
	now := time.Now()
	b := newTestBreaker(&now)
	boom := errors.New("boom")

	// 3 failures, MinSamples is 4 — a couple of unlucky calls at low traffic
	// must not take a dependency out of rotation.
	for i := 0; i < 3; i++ {
		_ = b.Do(func() error { return boom })
	}
	if b.State() != Closed {
		t.Fatalf("expected still closed, got %s", b.State())
	}
}

func TestBreakerRecoversThroughHalfOpen(t *testing.T) {
	now := time.Now()
	b := newTestBreaker(&now)
	boom := errors.New("boom")

	for i := 0; i < 4; i++ {
		_ = b.Do(func() error { return boom })
	}

	now = now.Add(11 * time.Second)
	if got := b.State(); got != HalfOpen {
		t.Fatalf("expected half-open after cool-down, got %s", got)
	}

	if err := b.Do(func() error { return nil }); err != nil {
		t.Fatalf("probe should be allowed through: %v", err)
	}
	if b.State() != Closed {
		t.Fatalf("a successful probe should close the breaker, got %s", b.State())
	}
}

func TestFailedProbeReopens(t *testing.T) {
	now := time.Now()
	b := newTestBreaker(&now)
	boom := errors.New("boom")

	for i := 0; i < 4; i++ {
		_ = b.Do(func() error { return boom })
	}
	now = now.Add(11 * time.Second)

	_ = b.Do(func() error { return boom })
	if b.State() != Open {
		t.Fatalf("a failed probe should reopen the breaker, got %s", b.State())
	}

	// And the cool-down timer restarts, so the next call is still rejected.
	now = now.Add(time.Second)
	if err := b.Do(func() error { return nil }); !errors.Is(err, ErrOpen) {
		t.Fatalf("expected ErrOpen during the fresh cool-down, got %v", err)
	}
}

func TestHalfOpenLimitsConcurrentProbes(t *testing.T) {
	now := time.Now()
	b := newTestBreaker(&now)
	boom := errors.New("boom")

	for i := 0; i < 4; i++ {
		_ = b.Do(func() error { return boom })
	}
	now = now.Add(11 * time.Second)

	// Enter the probe without completing it, then confirm a second concurrent
	// probe is rejected — a recovering dependency must not be stampeded.
	if err := b.allow(); err != nil {
		t.Fatalf("first probe should be allowed: %v", err)
	}
	if err := b.allow(); !errors.Is(err, ErrOpen) {
		t.Fatalf("second concurrent probe should be rejected, got %v", err)
	}
}

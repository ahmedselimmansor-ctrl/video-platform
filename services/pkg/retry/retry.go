// Package retry implements the platform-wide retry policy: exponential backoff
// with full jitter, bounded attempts, and an explicit notion of which failures
// are worth retrying at all.
//
// The policy is described in docs/01-system-design.md#idempotency-retry-exponential-backoff
// and is implemented identically in the JVM, Node, and Python services.
package retry

import (
	"context"
	"errors"
	"math"
	"math/rand/v2"
	"time"
)

// Policy controls how a call is retried.
type Policy struct {
	// MaxAttempts includes the initial attempt. Zero means DefaultPolicy's value.
	MaxAttempts int
	// Base is the first backoff interval.
	Base time.Duration
	// Cap bounds any single backoff interval.
	Cap time.Duration
	// Retryable decides whether an error is worth another attempt. When nil,
	// every non-nil error that is not a context error is retried.
	Retryable func(error) bool
}

// DefaultPolicy matches the values documented for every service in the platform.
var DefaultPolicy = Policy{
	MaxAttempts: 5,
	Base:        100 * time.Millisecond,
	Cap:         30 * time.Second,
	Retryable:   IsRetryable,
}

func (p Policy) withDefaults() Policy {
	if p.MaxAttempts <= 0 {
		p.MaxAttempts = DefaultPolicy.MaxAttempts
	}
	if p.Base <= 0 {
		p.Base = DefaultPolicy.Base
	}
	if p.Cap <= 0 {
		p.Cap = DefaultPolicy.Cap
	}
	if p.Retryable == nil {
		p.Retryable = IsRetryable
	}
	return p
}

// Permanent wraps an error so that Do stops immediately rather than retrying.
// Use it when a retry cannot possibly change the answer.
type Permanent struct{ Err error }

func (e *Permanent) Error() string { return e.Err.Error() }
func (e *Permanent) Unwrap() error { return e.Err }

// AsPermanent marks err as non-retryable.
func AsPermanent(err error) error {
	if err == nil {
		return nil
	}
	return &Permanent{Err: err}
}

// Temporary marks an error as retryable even when the default classifier would
// give up on it.
type Temporary struct{ Err error }

func (e *Temporary) Error() string { return e.Err.Error() }
func (e *Temporary) Unwrap() error { return e.Err }

// AsTemporary marks err as retryable.
func AsTemporary(err error) error {
	if err == nil {
		return nil
	}
	return &Temporary{Err: err}
}

// IsRetryable is the default classifier. Context cancellation and errors
// explicitly marked Permanent are never retried.
func IsRetryable(err error) bool {
	if err == nil {
		return false
	}
	var perm *Permanent
	if errors.As(err, &perm) {
		return false
	}
	var temp *Temporary
	if errors.As(err, &temp) {
		return true
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	return true
}

// Backoff returns the delay before the given attempt (0-indexed), applying full
// jitter: delay = random(0, min(cap, base*2^attempt)).
//
// Full jitter rather than a fixed multiplier is deliberate. Without it, every
// pod that failed against the same downstream retries in lockstep and recreates
// the outage the moment it recovers.
func (p Policy) Backoff(attempt int) time.Duration {
	p = p.withDefaults()
	if attempt < 0 {
		attempt = 0
	}
	// Guard the shift: 2^attempt overflows quickly and float64 saturates cleanly.
	exp := math.Ldexp(float64(p.Base), attempt)
	capped := math.Min(exp, float64(p.Cap))
	if capped <= 0 {
		return 0
	}
	return time.Duration(rand.Float64() * capped)
}

// Do runs fn until it succeeds, the policy is exhausted, the error is judged
// non-retryable, or ctx is done. It returns the last error observed.
func Do(ctx context.Context, p Policy, fn func(ctx context.Context) error) error {
	p = p.withDefaults()

	var lastErr error
	for attempt := 0; attempt < p.MaxAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			if lastErr != nil {
				return errors.Join(lastErr, err)
			}
			return err
		}

		lastErr = fn(ctx)
		if lastErr == nil {
			return nil
		}
		if !p.Retryable(lastErr) {
			return unwrapMarker(lastErr)
		}
		if attempt == p.MaxAttempts-1 {
			break
		}

		delay := p.Backoff(attempt)
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return errors.Join(unwrapMarker(lastErr), ctx.Err())
		case <-timer.C:
		}
	}
	return unwrapMarker(lastErr)
}

// DoValue is Do for a function that produces a value.
func DoValue[T any](ctx context.Context, p Policy, fn func(ctx context.Context) (T, error)) (T, error) {
	var out T
	err := Do(ctx, p, func(ctx context.Context) error {
		v, err := fn(ctx)
		if err != nil {
			return err
		}
		out = v
		return nil
	})
	return out, err
}

// unwrapMarker strips the Permanent/Temporary wrappers so callers see the
// original error in logs and comparisons.
func unwrapMarker(err error) error {
	var perm *Permanent
	if errors.As(err, &perm) {
		return perm.Err
	}
	var temp *Temporary
	if errors.As(err, &temp) {
		return temp.Err
	}
	return err
}

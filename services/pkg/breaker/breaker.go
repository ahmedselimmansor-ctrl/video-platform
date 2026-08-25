// Package breaker implements the circuit breaker every outbound client wraps
// its retry policy in.
//
// Retries amplify load on a struggling dependency: five pods each retrying five
// times turns a 20% failure rate into 5x the traffic at exactly the moment the
// dependency can least afford it. The breaker bounds that amplification by
// failing fast once a dependency is clearly unhealthy.
package breaker

import (
	"errors"
	"sync"
	"time"
)

// ErrOpen is returned instead of calling through when the circuit is open.
var ErrOpen = errors.New("circuit breaker open")

type State int

const (
	// Closed: calls pass through, failures are counted.
	Closed State = iota
	// Open: calls fail immediately without touching the dependency.
	Open
	// HalfOpen: a limited number of probe calls decide whether to close.
	HalfOpen
)

func (s State) String() string {
	switch s {
	case Closed:
		return "closed"
	case Open:
		return "open"
	case HalfOpen:
		return "half_open"
	default:
		return "unknown"
	}
}

// Config matches the values documented in docs/01-system-design.md#circuit-breakers.
type Config struct {
	// Name identifies the breaker in metrics and logs.
	Name string
	// Window is the number of recent results the failure ratio is computed over.
	Window int
	// FailureRatio in [0,1] that trips the breaker once MinSamples is reached.
	FailureRatio float64
	// MinSamples avoids tripping on a handful of unlucky calls at low traffic.
	MinSamples int
	// OpenFor is how long the breaker stays open before probing.
	OpenFor time.Duration
	// HalfOpenProbes is how many concurrent probes are allowed while half-open.
	HalfOpenProbes int
	// Now is injectable for tests.
	Now func() time.Time
	// OnStateChange, when set, is called on every transition. Must not block.
	OnStateChange func(name string, from, to State)
}

func (c Config) withDefaults() Config {
	if c.Window <= 0 {
		c.Window = 30
	}
	if c.FailureRatio <= 0 {
		c.FailureRatio = 0.5
	}
	if c.MinSamples <= 0 {
		c.MinSamples = 10
	}
	if c.OpenFor <= 0 {
		c.OpenFor = 10 * time.Second
	}
	if c.HalfOpenProbes <= 0 {
		c.HalfOpenProbes = 1
	}
	if c.Now == nil {
		c.Now = time.Now
	}
	return c
}

// Breaker is safe for concurrent use.
type Breaker struct {
	cfg Config

	mu       sync.Mutex
	state    State
	results  []bool // ring buffer; true = failure
	pos      int
	filled   int
	openedAt time.Time
	probes   int
}

func New(cfg Config) *Breaker {
	cfg = cfg.withDefaults()
	return &Breaker{
		cfg:     cfg,
		state:   Closed,
		results: make([]bool, cfg.Window),
	}
}

func (b *Breaker) State() State {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.refresh()
	return b.state
}

// Do runs fn unless the circuit is open, in which case it returns ErrOpen
// without calling the dependency.
func (b *Breaker) Do(fn func() error) error {
	if err := b.allow(); err != nil {
		return err
	}
	err := fn()
	b.record(err == nil)
	return err
}

// DoValue is Do for a function that produces a value.
func DoValue[T any](b *Breaker, fn func() (T, error)) (T, error) {
	var zero T
	if err := b.allow(); err != nil {
		return zero, err
	}
	v, err := fn()
	b.record(err == nil)
	return v, err
}

func (b *Breaker) allow() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.refresh()

	switch b.state {
	case Open:
		return ErrOpen
	case HalfOpen:
		if b.probes >= b.cfg.HalfOpenProbes {
			return ErrOpen
		}
		b.probes++
		return nil
	default:
		return nil
	}
}

func (b *Breaker) record(success bool) {
	b.mu.Lock()
	defer b.mu.Unlock()

	if b.state == HalfOpen {
		if b.probes > 0 {
			b.probes--
		}
		if success {
			// One good probe is enough: the dependency is answering again.
			b.transition(Closed)
			b.reset()
		} else {
			// Still broken — back to open and restart the timer.
			b.transition(Open)
			b.openedAt = b.cfg.Now()
		}
		return
	}

	b.results[b.pos] = !success
	b.pos = (b.pos + 1) % len(b.results)
	if b.filled < len(b.results) {
		b.filled++
	}

	if b.state == Closed && b.filled >= b.cfg.MinSamples && b.failureRatio() >= b.cfg.FailureRatio {
		b.transition(Open)
		b.openedAt = b.cfg.Now()
	}
}

// refresh moves Open -> HalfOpen once the cool-down has elapsed. Callers must
// hold b.mu.
func (b *Breaker) refresh() {
	if b.state == Open && b.cfg.Now().Sub(b.openedAt) >= b.cfg.OpenFor {
		b.transition(HalfOpen)
		b.probes = 0
	}
}

func (b *Breaker) failureRatio() float64 {
	failures := 0
	for i := 0; i < b.filled; i++ {
		if b.results[i] {
			failures++
		}
	}
	return float64(failures) / float64(b.filled)
}

func (b *Breaker) reset() {
	for i := range b.results {
		b.results[i] = false
	}
	b.pos, b.filled, b.probes = 0, 0, 0
}

func (b *Breaker) transition(to State) {
	if b.state == to {
		return
	}
	from := b.state
	b.state = to
	if b.cfg.OnStateChange != nil {
		b.cfg.OnStateChange(b.cfg.Name, from, to)
	}
}

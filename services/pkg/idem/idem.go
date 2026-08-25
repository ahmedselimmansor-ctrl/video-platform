// Package idem implements the Idempotency-Key protocol used by every mutating
// endpoint.
//
// Pub/Sub is at-least-once and clients retry, so "apply this once" has to be
// enforced somewhere. The contract:
//
//	unseen key      -> acquire a lock, run the operation, store the response
//	seen, complete  -> return the stored response verbatim, do not re-run
//	seen, in flight -> 409 Conflict with Retry-After
//
// Where the operation writes to a database that can express the constraint
// directly (a unique index on (user_id, idempotency_key)), prefer that — it
// holds across pods without a distributed lock. This package covers the cases
// that cannot.
package idem

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/redis/go-redis/v9"
)

var (
	// ErrInFlight means another request holds the key right now.
	ErrInFlight = errors.New("idempotent operation already in flight")
	// ErrKeyMismatch means the key was reused with a different request body,
	// which is a client bug: the same key must mean the same operation.
	ErrKeyMismatch = errors.New("idempotency key reused with a different payload")
)

// Record is what we remember about a completed operation.
type Record struct {
	Status      int             `json:"status"`
	Body        json.RawMessage `json:"body"`
	RequestHash string          `json:"request_hash"`
	CompletedAt time.Time       `json:"completed_at"`
}

type Store struct {
	rdb     *redis.Client
	ttl     time.Duration
	lockFor time.Duration
	prefix  string
}

type Options struct {
	// TTL is how long a completed response is replayable. 24h matches the
	// documented client contract.
	TTL time.Duration
	// LockFor bounds how long an in-flight marker survives a crashed pod.
	// Too short and a slow operation gets run twice; too long and a crash
	// blocks the client until it expires.
	LockFor time.Duration
	Prefix  string
}

func NewStore(rdb *redis.Client, opts Options) *Store {
	if opts.TTL <= 0 {
		opts.TTL = 24 * time.Hour
	}
	if opts.LockFor <= 0 {
		opts.LockFor = 60 * time.Second
	}
	if opts.Prefix == "" {
		opts.Prefix = "idem"
	}
	return &Store{rdb: rdb, ttl: opts.TTL, lockFor: opts.LockFor, prefix: opts.Prefix}
}

func (s *Store) key(scope, key string) string {
	return fmt.Sprintf("%s:%s:%s", s.prefix, scope, key)
}

// Begin claims the key. It returns (nil, nil) when the caller should proceed
// with the operation, (record, nil) when a stored response should be replayed,
// and ErrInFlight when another request holds the key.
//
// requestHash binds the key to a specific payload so a client that reuses a key
// for a different operation gets an error instead of the wrong response.
func (s *Store) Begin(ctx context.Context, scope, key, requestHash string) (*Record, error) {
	k := s.key(scope, key)

	// SET NX is the whole lock: one winner, no read-then-write race.
	marker, _ := json.Marshal(Record{RequestHash: requestHash})
	ok, err := s.rdb.SetNX(ctx, k, marker, s.lockFor).Result()
	if err != nil {
		return nil, fmt.Errorf("idempotency begin: %w", err)
	}
	if ok {
		return nil, nil // we own it
	}

	raw, err := s.rdb.Get(ctx, k).Bytes()
	if errors.Is(err, redis.Nil) {
		// Expired between SetNX and Get. Rare; treat as in-flight and let the
		// client retry rather than risk a double-apply.
		return nil, ErrInFlight
	}
	if err != nil {
		return nil, fmt.Errorf("idempotency read: %w", err)
	}

	var rec Record
	if err := json.Unmarshal(raw, &rec); err != nil {
		return nil, fmt.Errorf("idempotency decode: %w", err)
	}
	if rec.RequestHash != "" && requestHash != "" && rec.RequestHash != requestHash {
		return nil, ErrKeyMismatch
	}
	if rec.Status == 0 {
		return nil, ErrInFlight
	}
	return &rec, nil
}

// Complete stores the response so a retry replays it instead of re-running the
// operation.
func (s *Store) Complete(ctx context.Context, scope, key, requestHash string, statusCode int, body any) error {
	encoded, err := json.Marshal(body)
	if err != nil {
		return fmt.Errorf("idempotency encode body: %w", err)
	}
	rec := Record{
		Status:      statusCode,
		Body:        encoded,
		RequestHash: requestHash,
		CompletedAt: time.Now().UTC(),
	}
	raw, err := json.Marshal(rec)
	if err != nil {
		return fmt.Errorf("idempotency encode record: %w", err)
	}
	if err := s.rdb.Set(ctx, s.key(scope, key), raw, s.ttl).Err(); err != nil {
		return fmt.Errorf("idempotency complete: %w", err)
	}
	return nil
}

// Abort releases the key after a failure so the client can retry immediately.
// Without this, a transient failure would block the same key for LockFor.
func (s *Store) Abort(ctx context.Context, scope, key string) error {
	return s.rdb.Del(ctx, s.key(scope, key)).Err()
}

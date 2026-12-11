// Package repo persists upload sessions.
//
// The schema is written to run unchanged on Postgres (local, Cloud SQL) and,
// with the type substitutions listed in docs/02-data-model.md, on Spanner.
package repo

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/ahmedselimmansor-ctrl/video-platform/services/upload-service/internal/domain"
)

// Repository is the persistence port. The service depends on this rather than
// on pgx so the business rules stay testable without a database.
type Repository interface {
	Create(ctx context.Context, s *domain.Session) error
	// FindByIdempotencyKey returns (nil, nil) when the key has not been used.
	FindByIdempotencyKey(ctx context.Context, userID, key string) (*domain.Session, error)
	Get(ctx context.Context, sessionID string) (*domain.Session, error)
	UpdateProgress(ctx context.Context, sessionID string, received int64, status domain.Status) error
	MarkCompleted(ctx context.Context, sessionID string, size int64, at time.Time) error
	UpdateStatus(ctx context.Context, sessionID string, status domain.Status) error
	// CountRecentUploads backs the per-user rate limit.
	CountRecentUploads(ctx context.Context, userID string, since time.Time) (int, error)
	// ListExpired drives the reaper that deletes abandoned staging objects.
	ListExpired(ctx context.Context, before time.Time, limit int) ([]*domain.Session, error)
}

// ErrDuplicateIdempotencyKey is returned when the unique index rejects a second
// insert for the same (user_id, idempotency_key).
var ErrDuplicateIdempotencyKey = errors.New("duplicate idempotency key")

type Postgres struct {
	pool *pgxpool.Pool
}

func NewPostgres(pool *pgxpool.Pool) *Postgres { return &Postgres{pool: pool} }

const columns = `session_id, user_id, video_id, idempotency_key, object_name,
	upload_url, content_type, declared_size, received_size, status,
	expires_at, completed_at, created_at`

func (p *Postgres) Create(ctx context.Context, s *domain.Session) error {
	const q = `
		INSERT INTO upload_sessions (
			session_id, user_id, video_id, idempotency_key, object_name,
			upload_url, content_type, declared_size, received_size, status,
			expires_at, created_at
		) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12)`

	_, err := p.pool.Exec(ctx, q,
		s.SessionID, s.UserID, s.VideoID, nullable(s.IdempotencyKey), s.ObjectName,
		s.UploadURL, s.ContentType, s.DeclaredSize, s.ReceivedSize, string(s.Status),
		s.ExpiresAt, s.CreatedAt,
	)
	if err != nil {
		// 23505 is unique_violation. Letting the database arbitrate means two
		// concurrent requests with the same key cannot both win, regardless of
		// which pods they land on.
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" {
			return ErrDuplicateIdempotencyKey
		}
		return fmt.Errorf("insert upload session: %w", err)
	}
	return nil
}

func (p *Postgres) FindByIdempotencyKey(ctx context.Context, userID, key string) (*domain.Session, error) {
	if key == "" {
		return nil, nil
	}
	q := `SELECT ` + columns + ` FROM upload_sessions WHERE user_id = $1 AND idempotency_key = $2`
	s, err := scanOne(p.pool.QueryRow(ctx, q, userID, key))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return s, err
}

func (p *Postgres) Get(ctx context.Context, sessionID string) (*domain.Session, error) {
	q := `SELECT ` + columns + ` FROM upload_sessions WHERE session_id = $1`
	s, err := scanOne(p.pool.QueryRow(ctx, q, sessionID))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.ErrSessionNotFound
	}
	return s, err
}

func (p *Postgres) UpdateProgress(ctx context.Context, sessionID string, received int64, status domain.Status) error {
	const q = `
		UPDATE upload_sessions
		   SET received_size = $2, status = $3
		 WHERE session_id = $1
		   AND status NOT IN ('completed','aborted','expired')`
	tag, err := p.pool.Exec(ctx, q, sessionID, received, string(status))
	if err != nil {
		return fmt.Errorf("update upload progress: %w", err)
	}
	if tag.RowsAffected() == 0 {
		// Either the session is gone or it already reached a terminal state.
		// Both mean "do not apply this update"; the caller re-reads to decide.
		return domain.ErrSessionTerminal
	}
	return nil
}

// MarkCompleted is guarded so that replaying the finalize event is a no-op
// rather than a second state transition.
func (p *Postgres) MarkCompleted(ctx context.Context, sessionID string, size int64, at time.Time) error {
	const q = `
		UPDATE upload_sessions
		   SET status = 'completed', received_size = $2, completed_at = $3
		 WHERE session_id = $1 AND status <> 'completed'`
	if _, err := p.pool.Exec(ctx, q, sessionID, size, at); err != nil {
		return fmt.Errorf("mark upload completed: %w", err)
	}
	return nil
}

func (p *Postgres) UpdateStatus(ctx context.Context, sessionID string, status domain.Status) error {
	const q = `UPDATE upload_sessions SET status = $2 WHERE session_id = $1`
	if _, err := p.pool.Exec(ctx, q, sessionID, string(status)); err != nil {
		return fmt.Errorf("update upload status: %w", err)
	}
	return nil
}

func (p *Postgres) CountRecentUploads(ctx context.Context, userID string, since time.Time) (int, error) {
	const q = `
		SELECT count(*) FROM upload_sessions
		 WHERE user_id = $1 AND created_at >= $2 AND status <> 'aborted'`
	var n int
	if err := p.pool.QueryRow(ctx, q, userID, since).Scan(&n); err != nil {
		return 0, fmt.Errorf("count recent uploads: %w", err)
	}
	return n, nil
}

func (p *Postgres) ListExpired(ctx context.Context, before time.Time, limit int) ([]*domain.Session, error) {
	q := `SELECT ` + columns + ` FROM upload_sessions
	       WHERE expires_at < $1 AND status IN ('pending','in_progress')
	       ORDER BY expires_at LIMIT $2`
	rows, err := p.pool.Query(ctx, q, before, limit)
	if err != nil {
		return nil, fmt.Errorf("list expired sessions: %w", err)
	}
	defer rows.Close()

	var out []*domain.Session
	for rows.Next() {
		s, err := scanOne(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

type scanner interface {
	Scan(dest ...any) error
}

func scanOne(row scanner) (*domain.Session, error) {
	var (
		s           domain.Session
		idemKey     *string
		status      string
		completedAt *time.Time
	)
	err := row.Scan(
		&s.SessionID, &s.UserID, &s.VideoID, &idemKey, &s.ObjectName,
		&s.UploadURL, &s.ContentType, &s.DeclaredSize, &s.ReceivedSize, &status,
		&s.ExpiresAt, &completedAt, &s.CreatedAt,
	)
	if err != nil {
		return nil, err
	}
	if idemKey != nil {
		s.IdempotencyKey = *idemKey
	}
	s.Status = domain.Status(status)
	s.CompletedAt = completedAt
	return &s, nil
}

func nullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}

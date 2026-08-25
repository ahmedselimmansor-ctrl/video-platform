package comments

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Repository is the persistence port.
type Repository interface {
	Create(ctx context.Context, c *Comment) error
	Get(ctx context.Context, commentID string) (*Comment, error)
	Update(ctx context.Context, commentID, body string, editedAt time.Time) error
	// SoftDelete keeps the row so the reply count and thread shape survive.
	SoftDelete(ctx context.Context, commentID string) error

	// ListTopLevel returns a video's top-level comments, newest first.
	ListTopLevel(ctx context.Context, videoID string, limit int, cursor string) ([]*Comment, string, error)
	// ListReplies returns a thread's replies, oldest first — a conversation
	// reads forwards, unlike a comment list.
	ListReplies(ctx context.Context, parentID string, limit int, cursor string) ([]*Comment, string, error)

	CountForVideo(ctx context.Context, videoID string) (int64, error)
}

type Postgres struct{ pool *pgxpool.Pool }

func NewPostgres(pool *pgxpool.Pool) *Postgres { return &Postgres{pool: pool} }

const commentColumns = `comment_id, video_id, author_id, parent_id, body,
	like_count, reply_count, status, created_at, edited_at`

func (p *Postgres) Create(ctx context.Context, c *Comment) error {
	// A transaction because creating a reply also bumps its parent's counter,
	// and a reply that exists with a stale count is a visible inconsistency.
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin comment transaction: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if c.CommentID == "" {
		c.CommentID = uuid.NewString()
	}

	const insert = `
		INSERT INTO comments (comment_id, video_id, author_id, parent_id, body, status, created_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7)`

	if _, err := tx.Exec(ctx, insert,
		c.CommentID, c.VideoID, c.AuthorID, c.ParentID, c.Body, string(c.Status), c.CreatedAt,
	); err != nil {
		return fmt.Errorf("insert comment: %w", err)
	}

	if c.IsReply() {
		const bump = `UPDATE comments SET reply_count = reply_count + 1 WHERE comment_id = $1`
		tag, err := tx.Exec(ctx, bump, *c.ParentID)
		if err != nil {
			return fmt.Errorf("bump reply count: %w", err)
		}
		if tag.RowsAffected() == 0 {
			// The parent was deleted between validation and insert.
			return ErrParentNotFound
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit comment: %w", err)
	}
	return nil
}

func (p *Postgres) Get(ctx context.Context, commentID string) (*Comment, error) {
	q := `SELECT ` + commentColumns + ` FROM comments WHERE comment_id = $1`

	c, err := scanComment(p.pool.QueryRow(ctx, q, commentID))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	return c, err
}

func (p *Postgres) Update(ctx context.Context, commentID, body string, editedAt time.Time) error {
	const q = `UPDATE comments SET body = $2, edited_at = $3 WHERE comment_id = $1 AND status <> 'removed'`

	tag, err := p.pool.Exec(ctx, q, commentID, body, editedAt)
	if err != nil {
		return fmt.Errorf("update comment: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// SoftDelete keeps the row. Hard-deleting a comment that has replies would
// orphan the thread and make the parent's reply count wrong.
func (p *Postgres) SoftDelete(ctx context.Context, commentID string) error {
	const q = `UPDATE comments SET status = 'removed', body = '' WHERE comment_id = $1`

	tag, err := p.pool.Exec(ctx, q, commentID)
	if err != nil {
		return fmt.Errorf("delete comment: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// ListTopLevel pages on (created_at, comment_id) rather than an offset: an
// offset drifts as comments arrive underneath the reader, which on an active
// video means duplicated and skipped rows on every page turn.
func (p *Postgres) ListTopLevel(ctx context.Context, videoID string, limit int, cursor string) ([]*Comment, string, error) {
	at, id, err := decodeCursor(cursor)
	if err != nil {
		return nil, "", err
	}

	// Every placeholder is cast explicitly. Postgres resolves the types of all
	// three comparison branches even though the first short-circuits them, so
	// an uncast $3 is matched against comment_id (uuid) and a first page — which
	// has no cursor — fails with "invalid input syntax for type uuid".
	q := `SELECT ` + commentColumns + ` FROM comments
	       WHERE video_id = $1::uuid
	         AND parent_id IS NULL
	         AND status <> 'removed'
	         AND ($2::timestamptz IS NULL
	              OR created_at < $2::timestamptz
	              OR (created_at = $2::timestamptz AND comment_id < $3::uuid))
	       ORDER BY created_at DESC, comment_id DESC
	       LIMIT $4`

	return p.page(ctx, q, limit, videoID, at, id)
}

// ListReplies is ascending: a conversation reads forwards, unlike a list of
// independent comments.
func (p *Postgres) ListReplies(ctx context.Context, parentID string, limit int, cursor string) ([]*Comment, string, error) {
	at, id, err := decodeCursor(cursor)
	if err != nil {
		return nil, "", err
	}

	q := `SELECT ` + commentColumns + ` FROM comments
	       WHERE parent_id = $1::uuid
	         AND status <> 'removed'
	         AND ($2::timestamptz IS NULL
	              OR created_at > $2::timestamptz
	              OR (created_at = $2::timestamptz AND comment_id > $3::uuid))
	       ORDER BY created_at ASC, comment_id ASC
	       LIMIT $4`

	return p.page(ctx, q, limit, parentID, at, id)
}

func (p *Postgres) page(ctx context.Context, q string, limit int, key string, at *time.Time, id string) ([]*Comment, string, error) {
	// An empty cursor ID must go to Postgres as NULL, not "". The cast to uuid
	// rejects the empty string outright, and NULL is what the IS NULL branch
	// above is actually testing for.
	var cursorID any
	if id != "" {
		cursorID = id
	}

	// One extra row tells us whether another page exists without a count query.
	rows, err := p.pool.Query(ctx, q, key, at, cursorID, limit+1)
	if err != nil {
		return nil, "", fmt.Errorf("list comments: %w", err)
	}
	defer rows.Close()

	var out []*Comment
	for rows.Next() {
		c, err := scanComment(rows)
		if err != nil {
			return nil, "", err
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, "", err
	}

	next := ""
	if len(out) > limit {
		out = out[:limit]
		last := out[len(out)-1]
		next = encodeCursor(last.CreatedAt, last.CommentID)
	}
	return out, next, nil
}

func (p *Postgres) CountForVideo(ctx context.Context, videoID string) (int64, error) {
	const q = `SELECT count(*) FROM comments WHERE video_id = $1 AND status = 'visible'`

	var n int64
	if err := p.pool.QueryRow(ctx, q, videoID).Scan(&n); err != nil {
		return 0, fmt.Errorf("count comments: %w", err)
	}
	return n, nil
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanComment(row rowScanner) (*Comment, error) {
	var (
		c        Comment
		parentID *string
		status   string
		editedAt *time.Time
	)
	err := row.Scan(
		&c.CommentID, &c.VideoID, &c.AuthorID, &parentID, &c.Body,
		&c.LikeCount, &c.ReplyCount, &status, &c.CreatedAt, &editedAt,
	)
	if err != nil {
		return nil, err
	}
	c.ParentID = parentID
	c.Status = Status(status)
	c.EditedAt = editedAt
	return &c, nil
}

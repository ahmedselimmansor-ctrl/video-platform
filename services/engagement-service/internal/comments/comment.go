// Package comments implements threaded comments.
//
// Comments live in Postgres rather than Bigtable: the volume is moderate, the
// access pattern is relational (a thread is a self-join), and read-your-writes
// matters — a user who posts a comment and does not immediately see it will
// post it again. See docs/02-data-model.md#postgres-cloud-sql.
package comments

import (
	"errors"
	"strings"
	"time"
	"unicode/utf8"
)

type Status string

const (
	StatusVisible Status = "visible"
	// StatusHeld is set by the moderation scan; the author still sees it.
	StatusHeld    Status = "held"
	StatusRemoved Status = "removed"
)

type Comment struct {
	CommentID  string
	VideoID    string
	AuthorID   string
	ParentID   *string
	Body       string
	LikeCount  int64
	ReplyCount int64
	Status     Status
	CreatedAt  time.Time
	EditedAt   *time.Time
}

// Visibility rules.
//
// A held comment is shown to its author so the experience is not "my comment
// vanished", but to nobody else. Hiding it from the author too is what makes
// people repost the same thing three times.
func (c *Comment) VisibleTo(viewerID string) bool {
	switch c.Status {
	case StatusVisible:
		return true
	case StatusHeld:
		return c.AuthorID == viewerID
	default:
		return false
	}
}

func (c *Comment) IsReply() bool { return c.ParentID != nil && *c.ParentID != "" }

const (
	MaxBodyLength = 10_000
	MinBodyLength = 1
	// EditWindow bounds how long a comment stays editable. Unlimited editing
	// lets someone bait replies and then rewrite the comment they earned them
	// with.
	EditWindow = 15 * time.Minute
	// MaxThreadDepth is 1: replies attach to a top-level comment, never to
	// another reply. Arbitrary nesting is unreadable on a phone and turns the
	// read query into a recursive CTE.
	MaxThreadDepth = 1
)

var (
	ErrEmptyBody        = errors.New("comment body is empty")
	ErrBodyTooLong      = errors.New("comment body is too long")
	ErrNotFound         = errors.New("comment not found")
	ErrNotAuthor        = errors.New("only the author may modify this comment")
	ErrEditWindowClosed = errors.New("this comment can no longer be edited")
	ErrNestingTooDeep   = errors.New("replies cannot be nested further")
	ErrParentNotFound   = errors.New("the comment being replied to does not exist")
)

// NormaliseBody trims and collapses whitespace.
//
// Collapsing runs of blank lines matters: without it a comment can be padded
// with newlines until it occupies the whole viewport, which is a layout attack
// rather than a formatting preference.
func NormaliseBody(raw string) string {
	trimmed := strings.TrimSpace(raw)

	var out strings.Builder
	blankRun := 0
	for _, line := range strings.Split(trimmed, "\n") {
		line = strings.TrimRight(line, " \t\r")
		if line == "" {
			blankRun++
			if blankRun > 1 {
				continue
			}
		} else {
			blankRun = 0
		}
		out.WriteString(line)
		out.WriteString("\n")
	}
	return strings.TrimSpace(out.String())
}

// ValidateBody checks length in runes, not bytes.
//
// A byte limit rejects a perfectly ordinary comment written in Arabic or
// Japanese at a third of the length an English one is allowed.
func ValidateBody(body string) error {
	if body == "" {
		return ErrEmptyBody
	}
	length := utf8.RuneCountInString(body)
	if length < MinBodyLength {
		return ErrEmptyBody
	}
	if length > MaxBodyLength {
		return ErrBodyTooLong
	}
	return nil
}

// CanEdit reports whether the author may still edit.
func (c *Comment) CanEdit(actorID string, now time.Time) error {
	if c.AuthorID != actorID {
		return ErrNotAuthor
	}
	if now.Sub(c.CreatedAt) > EditWindow {
		return ErrEditWindowClosed
	}
	return nil
}

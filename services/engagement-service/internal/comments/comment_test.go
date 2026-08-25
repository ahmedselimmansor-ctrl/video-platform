package comments

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func TestValidateBodyCountsRunesNotBytes(t *testing.T) {
	// A byte limit would reject an ordinary Arabic or Japanese comment at a
	// third of the length an English one is allowed.
	arabic := strings.Repeat("م", MaxBodyLength)
	if err := ValidateBody(arabic); err != nil {
		t.Errorf("a %d-rune Arabic comment should be accepted: %v", MaxBodyLength, err)
	}

	if err := ValidateBody(strings.Repeat("م", MaxBodyLength+1)); !errors.Is(err, ErrBodyTooLong) {
		t.Errorf("expected ErrBodyTooLong, got %v", err)
	}
}

func TestValidateBodyRejectsEmpty(t *testing.T) {
	for _, body := range []string{"", " ", "\n\n"} {
		if err := ValidateBody(NormaliseBody(body)); !errors.Is(err, ErrEmptyBody) {
			t.Errorf("%q should be rejected as empty, got %v", body, err)
		}
	}
}

func TestNormaliseBodyCollapsesBlankLineRuns(t *testing.T) {
	// Padding a comment with newlines until it fills the viewport is a layout
	// attack, not a formatting preference.
	input := "first\n\n\n\n\n\n\nsecond"
	got := NormaliseBody(input)

	if strings.Contains(got, "\n\n\n") {
		t.Fatalf("expected blank-line runs to collapse, got %q", got)
	}
	if got != "first\n\nsecond" {
		t.Fatalf("got %q, want %q", got, "first\n\nsecond")
	}
}

func TestNormaliseBodyTrimsTrailingWhitespace(t *testing.T) {
	if got := NormaliseBody("  hello   \n  world  \n\n"); got != "hello\n  world" {
		t.Fatalf("got %q", got)
	}
}

func TestVisibleTo(t *testing.T) {
	author := "user-1"
	other := "user-2"

	visible := &Comment{AuthorID: author, Status: StatusVisible}
	if !visible.VisibleTo(other) {
		t.Error("a visible comment should be visible to everyone")
	}

	// The author still sees their held comment — otherwise it looks like it
	// vanished and they post it again.
	held := &Comment{AuthorID: author, Status: StatusHeld}
	if !held.VisibleTo(author) {
		t.Error("a held comment should still be visible to its author")
	}
	if held.VisibleTo(other) {
		t.Error("a held comment must not be visible to others")
	}

	removed := &Comment{AuthorID: author, Status: StatusRemoved}
	if removed.VisibleTo(author) || removed.VisibleTo(other) {
		t.Error("a removed comment should be visible to nobody")
	}
}

func TestCanEdit(t *testing.T) {
	created := time.Date(2026, 8, 24, 12, 0, 0, 0, time.UTC)
	c := &Comment{AuthorID: "user-1", CreatedAt: created}

	if err := c.CanEdit("user-2", created.Add(time.Minute)); !errors.Is(err, ErrNotAuthor) {
		t.Errorf("expected ErrNotAuthor, got %v", err)
	}
	if err := c.CanEdit("user-1", created.Add(time.Minute)); err != nil {
		t.Errorf("the author should be able to edit inside the window: %v", err)
	}

	// Unlimited editing lets someone bait replies and then rewrite the comment
	// that earned them.
	if err := c.CanEdit("user-1", created.Add(EditWindow+time.Second)); !errors.Is(err, ErrEditWindowClosed) {
		t.Errorf("expected ErrEditWindowClosed, got %v", err)
	}
}

func TestIsReply(t *testing.T) {
	parent := "comment-1"
	empty := ""

	if (&Comment{}).IsReply() {
		t.Error("a comment with no parent is not a reply")
	}
	if (&Comment{ParentID: &empty}).IsReply() {
		t.Error("an empty parent ID is not a reply")
	}
	if !(&Comment{ParentID: &parent}).IsReply() {
		t.Error("a comment with a parent is a reply")
	}
}

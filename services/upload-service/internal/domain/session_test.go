package domain

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func TestValidateNewUploadAcceptsSupportedTypes(t *testing.T) {
	for ct := range AllowedContentTypes {
		if err := ValidateNewUpload(ct, 50<<20, MaxSizeDefault); err != nil {
			t.Errorf("%s should be accepted: %v", ct, err)
		}
	}
}

func TestValidateNewUploadRejectsUnknownType(t *testing.T) {
	// A rejected type is the first line of defence: it stops us minting a
	// signed URL for something we will never be able to transcode.
	for _, ct := range []string{"application/zip", "text/html", "image/png", "video/x-flv", ""} {
		err := ValidateNewUpload(ct, 50<<20, MaxSizeDefault)
		if !errors.Is(err, ErrUnsupportedContentType) {
			t.Errorf("%q should be rejected, got %v", ct, err)
		}
	}
}

func TestValidateNewUploadIsCaseInsensitive(t *testing.T) {
	if err := ValidateNewUpload("VIDEO/MP4", 50<<20, MaxSizeDefault); err != nil {
		t.Errorf("content type matching should be case-insensitive: %v", err)
	}
}

func TestValidateNewUploadEnforcesSizeBounds(t *testing.T) {
	if err := ValidateNewUpload("video/mp4", MaxSizeDefault+1, MaxSizeDefault); !errors.Is(err, ErrSizeTooLarge) {
		t.Errorf("expected ErrSizeTooLarge, got %v", err)
	}
	if err := ValidateNewUpload("video/mp4", 10, MaxSizeDefault); !errors.Is(err, ErrSizeTooSmall) {
		t.Errorf("expected ErrSizeTooSmall, got %v", err)
	}
	// A creator's larger ceiling must actually be honoured.
	if err := ValidateNewUpload("video/mp4", 4<<30, MaxSizeForRole("creator")); err != nil {
		t.Errorf("creator tier should allow 4 GiB: %v", err)
	}
}

func TestMaxSizeForRole(t *testing.T) {
	if got := MaxSizeForRole("viewer"); got != MaxSizeDefault {
		t.Errorf("viewer: got %d, want %d", got, MaxSizeDefault)
	}
	if got := MaxSizeForRole("creator"); got != MaxSizeCreator {
		t.Errorf("creator: got %d, want %d", got, MaxSizeCreator)
	}
	// An unrecognised role must fall back to the smaller limit, not the larger.
	if got := MaxSizeForRole("nonsense"); got != MaxSizeDefault {
		t.Errorf("unknown role should get the default ceiling, got %d", got)
	}
}

// The client-supplied filename must never reach the object path — otherwise
// "../../etc/passwd" or "clip.mp4.html" becomes our problem.
func TestBuildObjectNameIgnoresClientFilename(t *testing.T) {
	name := BuildObjectName("user-1", "video-1", "video/mp4")
	if name != "staging/user-1/video-1.mp4" {
		t.Fatalf("got %q", name)
	}
	if strings.Contains(name, "..") {
		t.Fatalf("object name must not contain traversal segments: %q", name)
	}
}

func TestBuildObjectNameFallsBackForUnknownType(t *testing.T) {
	if got := BuildObjectName("u", "v", "application/zip"); got != "staging/u/v.bin" {
		t.Fatalf("got %q, want staging/u/v.bin", got)
	}
}

func TestSessionExpiry(t *testing.T) {
	now := time.Now()
	s := &Session{ExpiresAt: now.Add(time.Minute)}
	if s.IsExpired(now) {
		t.Error("session should not be expired yet")
	}
	if !s.IsExpired(now.Add(2 * time.Minute)) {
		t.Error("session should be expired")
	}
}

func TestSessionIsTerminal(t *testing.T) {
	for _, tc := range []struct {
		status Status
		want   bool
	}{
		{StatusPending, false},
		{StatusInProgress, false},
		{StatusCompleted, true},
		{StatusAborted, true},
		{StatusExpired, true},
	} {
		if got := (&Session{Status: tc.status}).IsTerminal(); got != tc.want {
			t.Errorf("%s: got %v, want %v", tc.status, got, tc.want)
		}
	}
}

// GCS requires resumable chunk sizes to be a multiple of 256 KiB.
func TestChunkSizeIsGCSCompatible(t *testing.T) {
	if ChunkSize%(256<<10) != 0 {
		t.Fatalf("chunk size %d is not a multiple of 256 KiB", ChunkSize)
	}
}

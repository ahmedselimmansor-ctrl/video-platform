// Package domain holds the upload-service entities and the rules that do not
// depend on storage or transport.
package domain

import (
	"errors"
	"fmt"
	"path"
	"strings"
	"time"
)

type Status string

const (
	StatusPending    Status = "pending"
	StatusInProgress Status = "in_progress"
	StatusCompleted  Status = "completed"
	StatusExpired    Status = "expired"
	StatusAborted    Status = "aborted"
)

// Session is one resumable upload. It is created before the signed URL is
// minted, so a crashed upload is always discoverable and resumable rather than
// an orphaned object with no owner.
type Session struct {
	SessionID      string
	UserID         string
	VideoID        string
	IdempotencyKey string
	ObjectName     string
	UploadURL      string
	ContentType    string
	DeclaredSize   int64
	ReceivedSize   int64
	Status         Status
	ExpiresAt      time.Time
	CompletedAt    *time.Time
	CreatedAt      time.Time
}

func (s *Session) IsExpired(now time.Time) bool {
	return now.After(s.ExpiresAt)
}

// IsTerminal reports whether the session can still change state.
func (s *Session) IsTerminal() bool {
	return s.Status == StatusCompleted || s.Status == StatusAborted || s.Status == StatusExpired
}

// Upload limits. Chunk size must be a multiple of 256 KiB for GCS resumable
// uploads; 8 MiB balances request overhead against how much work is lost when a
// chunk fails.
const (
	ChunkSize        int64 = 8 << 20
	MaxSizeDefault   int64 = 2 << 30  // 2 GiB
	MaxSizeCreator   int64 = 16 << 30 // 16 GiB
	MinSize          int64 = 1 << 10
	SessionTTL             = 30 * time.Minute
	StagingRetention       = 7 * 24 * time.Hour
)

// AllowedContentTypes is an allowlist, not a blocklist: anything not named here
// is rejected. The real container format is verified again by transcode-service
// with ffprobe, because a Content-Type header is a client claim, not a fact.
var AllowedContentTypes = map[string]string{
	"video/mp4":        ".mp4",
	"video/quicktime":  ".mov",
	"video/x-matroska": ".mkv",
	"video/webm":       ".webm",
	"video/x-msvideo":  ".avi",
}

var (
	ErrUnsupportedContentType = errors.New("unsupported content type")
	ErrSizeTooLarge           = errors.New("file too large")
	ErrSizeTooSmall           = errors.New("file too small")
	ErrSessionNotFound        = errors.New("upload session not found")
	ErrSessionExpired         = errors.New("upload session expired")
	ErrSessionTerminal        = errors.New("upload session already finished")
	ErrNotOwner               = errors.New("session belongs to another user")
	ErrQuotaExceeded          = errors.New("upload quota exceeded")
)

// ValidateNewUpload applies the checks that can be made before any bytes move.
// maxSize varies by tier, so it is a parameter rather than a constant here.
func ValidateNewUpload(contentType string, sizeBytes, maxSize int64) error {
	if _, ok := AllowedContentTypes[strings.ToLower(contentType)]; !ok {
		return fmt.Errorf("%w: %s", ErrUnsupportedContentType, contentType)
	}
	if sizeBytes > maxSize {
		return fmt.Errorf("%w: %d bytes exceeds the %d byte limit", ErrSizeTooLarge, sizeBytes, maxSize)
	}
	if sizeBytes < MinSize {
		return fmt.Errorf("%w: %d bytes", ErrSizeTooSmall, sizeBytes)
	}
	return nil
}

// MaxSizeForRole returns the upload ceiling for a role.
func MaxSizeForRole(role string) int64 {
	switch role {
	case "creator", "moderator", "admin":
		return MaxSizeCreator
	default:
		return MaxSizeDefault
	}
}

// BuildObjectName produces the staging path. The user ID prefix means an
// object's owner is legible from the path alone, and it gives IAM a natural
// boundary if per-user conditions are ever needed.
//
// The filename supplied by the client is never used in the path — only its
// extension, and only after the extension has been derived from the validated
// content type. That removes path traversal and content-sniffing tricks in one
// step.
func BuildObjectName(userID, videoID, contentType string) string {
	ext, ok := AllowedContentTypes[strings.ToLower(contentType)]
	if !ok {
		ext = ".bin"
	}
	return path.Join("staging", userID, videoID+ext)
}

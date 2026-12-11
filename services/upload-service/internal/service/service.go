// Package service holds the upload-service business rules.
package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"

	"github.com/ahmedselimmansor-ctrl/video-platform/services/pkg/log"
	"github.com/ahmedselimmansor-ctrl/video-platform/services/pkg/retry"
	"github.com/ahmedselimmansor-ctrl/video-platform/services/upload-service/internal/domain"
	"github.com/ahmedselimmansor-ctrl/video-platform/services/upload-service/internal/repo"
	"github.com/ahmedselimmansor-ctrl/video-platform/services/upload-service/internal/storage"
)

// Quotas bound how much a single user can start. They exist to stop one account
// from filling the staging bucket, not to stop legitimate creators.
type Quotas struct {
	PerHour int
	PerDay  int
}

var DefaultQuotas = Quotas{PerHour: 10, PerDay: 50}

type Service struct {
	repo    repo.Repository
	storage storage.Backend
	quotas  Quotas
	now     func() time.Time
}

type Options struct {
	Quotas Quotas
	// Now is injectable so expiry logic is testable without sleeping.
	Now func() time.Time
}

func New(r repo.Repository, s storage.Backend, opts Options) *Service {
	if opts.Quotas.PerHour == 0 {
		opts.Quotas = DefaultQuotas
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	return &Service{repo: r, storage: s, quotas: opts.Quotas, now: opts.Now}
}

type CreateRequest struct {
	UserID         string
	UserRole       string
	Filename       string
	ContentType    string
	SizeBytes      int64
	IdempotencyKey string
}

// Create mints a resumable upload session.
//
// Order matters here. The session row is written *before* the signed URL is
// handed out, so there is never an object in the staging bucket that we cannot
// attribute to a user and a video. The reverse order would leave orphans behind
// every time a pod died between the two steps.
func (s *Service) Create(ctx context.Context, req CreateRequest) (*domain.Session, error) {
	l := log.FromContext(ctx)

	// Idempotency first: a retry must not consume quota or mint a second URL.
	if req.IdempotencyKey != "" {
		existing, err := s.repo.FindByIdempotencyKey(ctx, req.UserID, req.IdempotencyKey)
		if err != nil {
			return nil, fmt.Errorf("lookup idempotency key: %w", err)
		}
		if existing != nil {
			l.Info("replaying idempotent upload session",
				slog.String("session_id", existing.SessionID))
			return existing, nil
		}
	}

	maxSize := domain.MaxSizeForRole(req.UserRole)
	if err := domain.ValidateNewUpload(req.ContentType, req.SizeBytes, maxSize); err != nil {
		return nil, err
	}
	if err := s.checkQuota(ctx, req.UserID); err != nil {
		return nil, err
	}

	now := s.now().UTC()
	session := &domain.Session{
		SessionID:      uuid.NewString(),
		UserID:         req.UserID,
		VideoID:        uuid.NewString(),
		IdempotencyKey: req.IdempotencyKey,
		ContentType:    req.ContentType,
		DeclaredSize:   req.SizeBytes,
		Status:         domain.StatusPending,
		ExpiresAt:      now.Add(domain.SessionTTL),
		CreatedAt:      now,
	}
	session.ObjectName = domain.BuildObjectName(session.UserID, session.VideoID, req.ContentType)

	uri, err := retry.DoValue(ctx, retry.DefaultPolicy, func(ctx context.Context) (string, error) {
		return s.storage.CreateResumableSession(ctx, storage.ObjectSpec{
			Name:        session.ObjectName,
			ContentType: session.ContentType,
			SizeBytes:   session.DeclaredSize,
			Metadata: map[string]string{
				// transcode-service reads these back off the finalized object
				// and refuses to process anything it cannot tie to a session.
				"video-platform-session-id": session.SessionID,
				"video-platform-video-id":   session.VideoID,
				"video-platform-user-id":    session.UserID,
			},
		})
	})
	if err != nil {
		return nil, fmt.Errorf("create storage session: %w", err)
	}
	session.UploadURL = uri

	if err := s.repo.Create(ctx, session); err != nil {
		// Lost a race on the idempotency key: another request created the
		// session between our lookup and our insert. The winner's session is
		// the correct answer, so return it instead of failing.
		if errors.Is(err, repo.ErrDuplicateIdempotencyKey) {
			existing, findErr := s.repo.FindByIdempotencyKey(ctx, req.UserID, req.IdempotencyKey)
			if findErr == nil && existing != nil {
				s.cleanupOrphan(ctx, session.ObjectName)
				return existing, nil
			}
		}
		s.cleanupOrphan(ctx, session.ObjectName)
		return nil, fmt.Errorf("persist upload session: %w", err)
	}

	l.Info("upload session created",
		slog.String("session_id", session.SessionID),
		slog.String("video_id", session.VideoID),
		slog.Int64("declared_size", session.DeclaredSize))
	return session, nil
}

// Get returns the session, refreshing the committed byte offset from storage so
// a resuming client knows exactly where to continue from.
func (s *Service) Get(ctx context.Context, sessionID, userID string) (*domain.Session, error) {
	session, err := s.repo.Get(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	if session.UserID != userID {
		// Same response as a missing session: confirming that a session ID
		// exists but belongs to someone else is an enumeration oracle.
		return nil, domain.ErrSessionNotFound
	}
	if session.IsTerminal() {
		return session, nil
	}
	if session.IsExpired(s.now()) {
		_ = s.repo.UpdateStatus(ctx, sessionID, domain.StatusExpired)
		session.Status = domain.StatusExpired
		return session, nil
	}

	committed, err := s.storage.CommittedSize(ctx, session.UploadURL)
	if err != nil {
		// Progress is a nice-to-have; the session itself is still valid and the
		// client can query GCS directly. Don't fail the whole call for it.
		log.FromContext(ctx).Warn("could not read committed size",
			slog.String("session_id", sessionID), slog.String("error", err.Error()))
		return session, nil
	}

	if committed != session.ReceivedSize {
		status := domain.StatusInProgress
		if committed == 0 {
			status = domain.StatusPending
		}
		if err := s.repo.UpdateProgress(ctx, sessionID, committed, status); err != nil &&
			!errors.Is(err, domain.ErrSessionTerminal) {
			return nil, err
		}
		session.ReceivedSize = committed
		session.Status = status
	}
	return session, nil
}

// Complete records that the upload finished.
//
// This is a hint from the client that shortens perceived latency. The
// authoritative trigger is the GCS object.finalize event consumed by
// transcode-service, which is why this method verifies against storage rather
// than trusting the caller's word.
func (s *Service) Complete(ctx context.Context, sessionID, userID string) (*domain.Session, error) {
	session, err := s.repo.Get(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	if session.UserID != userID {
		return nil, domain.ErrSessionNotFound
	}
	if session.Status == domain.StatusCompleted {
		return session, nil // idempotent
	}
	if session.Status == domain.StatusAborted {
		return nil, domain.ErrSessionTerminal
	}

	size, err := s.storage.Stat(ctx, session.ObjectName)
	if err != nil {
		if errors.Is(err, storage.ErrObjectNotFound) {
			return nil, fmt.Errorf("%w: object has not been finalized", domain.ErrSessionTerminal)
		}
		return nil, fmt.Errorf("stat uploaded object: %w", err)
	}
	if size != session.DeclaredSize {
		// A mismatch means the client uploaded something other than what it
		// declared. Refusing here keeps a truncated or swapped file out of the
		// transcode pipeline.
		return nil, fmt.Errorf("%w: declared %d bytes, stored %d",
			domain.ErrSessionTerminal, session.DeclaredSize, size)
	}

	now := s.now().UTC()
	if err := s.repo.MarkCompleted(ctx, sessionID, size, now); err != nil {
		return nil, err
	}
	session.Status = domain.StatusCompleted
	session.ReceivedSize = size
	session.CompletedAt = &now

	log.FromContext(ctx).Info("upload completed",
		slog.String("session_id", sessionID),
		slog.String("video_id", session.VideoID),
		slog.Int64("size", size))
	return session, nil
}

// Abort cancels an in-flight upload and removes the staging object.
func (s *Service) Abort(ctx context.Context, sessionID, userID string) error {
	session, err := s.repo.Get(ctx, sessionID)
	if err != nil {
		return err
	}
	if session.UserID != userID {
		return domain.ErrSessionNotFound
	}
	if session.Status == domain.StatusCompleted {
		// Already handed to the pipeline; deleting the source now would strand
		// an in-progress transcode job.
		return domain.ErrSessionTerminal
	}

	if err := s.repo.UpdateStatus(ctx, sessionID, domain.StatusAborted); err != nil {
		return err
	}
	s.cleanupOrphan(ctx, session.ObjectName)
	return nil
}

// ReapExpired deletes staging objects for sessions that were never finished.
// Run periodically; it is safe to run concurrently in several pods because
// object deletion is idempotent and the status update is a no-op when repeated.
func (s *Service) ReapExpired(ctx context.Context, batch int) (int, error) {
	sessions, err := s.repo.ListExpired(ctx, s.now(), batch)
	if err != nil {
		return 0, err
	}
	reaped := 0
	for _, session := range sessions {
		if err := s.repo.UpdateStatus(ctx, session.SessionID, domain.StatusExpired); err != nil {
			log.FromContext(ctx).Warn("could not expire session",
				slog.String("session_id", session.SessionID),
				slog.String("error", err.Error()))
			continue
		}
		s.cleanupOrphan(ctx, session.ObjectName)
		reaped++
	}
	return reaped, nil
}

func (s *Service) checkQuota(ctx context.Context, userID string) error {
	now := s.now()

	hourly, err := s.repo.CountRecentUploads(ctx, userID, now.Add(-time.Hour))
	if err != nil {
		return fmt.Errorf("check hourly quota: %w", err)
	}
	if hourly >= s.quotas.PerHour {
		return fmt.Errorf("%w: %d uploads in the last hour (limit %d)",
			domain.ErrQuotaExceeded, hourly, s.quotas.PerHour)
	}

	daily, err := s.repo.CountRecentUploads(ctx, userID, now.Add(-24*time.Hour))
	if err != nil {
		return fmt.Errorf("check daily quota: %w", err)
	}
	if daily >= s.quotas.PerDay {
		return fmt.Errorf("%w: %d uploads in the last day (limit %d)",
			domain.ErrQuotaExceeded, daily, s.quotas.PerDay)
	}
	return nil
}

// cleanupOrphan is best-effort: the staging bucket's lifecycle rule is the
// backstop, so a failure here costs storage, not correctness.
func (s *Service) cleanupOrphan(ctx context.Context, objectName string) {
	// Use a detached context — this often runs while the caller's context is
	// already cancelled by the error path that triggered it.
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()

	if err := s.storage.Delete(cleanupCtx, objectName); err != nil {
		log.FromContext(ctx).Warn("could not delete staging object",
			slog.String("object", objectName), slog.String("error", err.Error()))
	}
}

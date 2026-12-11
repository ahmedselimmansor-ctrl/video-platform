package service

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/ahmedselimmansor-ctrl/video-platform/services/upload-service/internal/domain"
	"github.com/ahmedselimmansor-ctrl/video-platform/services/upload-service/internal/repo"
	"github.com/ahmedselimmansor-ctrl/video-platform/services/upload-service/internal/storage"
)

func newService(t *testing.T) (*Service, *repo.Memory, *storage.Memory, *time.Time) {
	t.Helper()
	r := repo.NewMemory()
	st := storage.NewMemory()
	now := time.Date(2026, 8, 24, 12, 0, 0, 0, time.UTC)
	svc := New(r, st, Options{Now: func() time.Time { return now }})
	return svc, r, st, &now
}

func validRequest() CreateRequest {
	return CreateRequest{
		UserID:      "user-1",
		UserRole:    "creator",
		Filename:    "clip.mp4",
		ContentType: "video/mp4",
		SizeBytes:   100 << 20,
	}
}

func TestCreateProducesUsableSession(t *testing.T) {
	svc, _, _, _ := newService(t)

	s, err := svc.Create(context.Background(), validRequest())
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if s.UploadURL == "" {
		t.Error("expected a resumable upload URL")
	}
	if s.VideoID == "" || s.SessionID == "" {
		t.Error("expected generated identifiers")
	}
	if s.Status != domain.StatusPending {
		t.Errorf("status: got %s, want pending", s.Status)
	}
	if s.ObjectName != "staging/user-1/"+s.VideoID+".mp4" {
		t.Errorf("unexpected object name %q", s.ObjectName)
	}
}

// A retried request must return the same session — not a second one — or a
// flaky client turns one upload into several orphaned staging objects.
func TestCreateIsIdempotent(t *testing.T) {
	svc, _, _, _ := newService(t)
	req := validRequest()
	req.IdempotencyKey = "key-abc"

	first, err := svc.Create(context.Background(), req)
	if err != nil {
		t.Fatalf("first create: %v", err)
	}
	second, err := svc.Create(context.Background(), req)
	if err != nil {
		t.Fatalf("second create: %v", err)
	}

	if first.SessionID != second.SessionID {
		t.Fatalf("expected the same session, got %s and %s", first.SessionID, second.SessionID)
	}
	if first.UploadURL != second.UploadURL {
		t.Error("expected the same upload URL to be replayed")
	}
}

// The interesting case is two requests racing, not two sequential ones: the
// unique constraint has to arbitrate, and the loser must return the winner's
// session rather than an error.
func TestCreateIdempotencyUnderConcurrency(t *testing.T) {
	svc, _, _, _ := newService(t)
	req := validRequest()
	req.IdempotencyKey = "racy-key"

	const n = 8
	var (
		wg      sync.WaitGroup
		mu      sync.Mutex
		results []*domain.Session
		errs    []error
	)
	wg.Add(n)
	for i := 0; i < n; i++ {
		go func() {
			defer wg.Done()
			s, err := svc.Create(context.Background(), req)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				errs = append(errs, err)
				return
			}
			results = append(results, s)
		}()
	}
	wg.Wait()

	if len(errs) > 0 {
		t.Fatalf("no request should fail, got %d errors, first: %v", len(errs), errs[0])
	}
	if len(results) != n {
		t.Fatalf("expected %d results, got %d", n, len(results))
	}
	for _, s := range results[1:] {
		if s.SessionID != results[0].SessionID {
			t.Fatalf("concurrent requests produced different sessions: %s vs %s",
				results[0].SessionID, s.SessionID)
		}
	}
}

func TestCreateRejectsUnsupportedType(t *testing.T) {
	svc, _, _, _ := newService(t)
	req := validRequest()
	req.ContentType = "application/zip"

	if _, err := svc.Create(context.Background(), req); !errors.Is(err, domain.ErrUnsupportedContentType) {
		t.Fatalf("expected ErrUnsupportedContentType, got %v", err)
	}
}

func TestCreateEnforcesRoleSpecificSizeLimit(t *testing.T) {
	svc, _, _, _ := newService(t)

	req := validRequest()
	req.UserRole = "viewer"
	req.SizeBytes = 4 << 30 // over the 2 GiB default ceiling
	if _, err := svc.Create(context.Background(), req); !errors.Is(err, domain.ErrSizeTooLarge) {
		t.Fatalf("viewer: expected ErrSizeTooLarge, got %v", err)
	}

	req.UserRole = "creator"
	if _, err := svc.Create(context.Background(), req); err != nil {
		t.Fatalf("creator should be allowed 4 GiB: %v", err)
	}
}

func TestCreateEnforcesHourlyQuota(t *testing.T) {
	svc, _, _, _ := newService(t)
	svc.quotas = Quotas{PerHour: 3, PerDay: 50}

	for i := 0; i < 3; i++ {
		if _, err := svc.Create(context.Background(), validRequest()); err != nil {
			t.Fatalf("upload %d should succeed: %v", i, err)
		}
	}
	if _, err := svc.Create(context.Background(), validRequest()); !errors.Is(err, domain.ErrQuotaExceeded) {
		t.Fatalf("expected ErrQuotaExceeded, got %v", err)
	}
}

// A quota is a rolling window, so it must free up as time passes.
func TestQuotaWindowRolls(t *testing.T) {
	svc, _, _, now := newService(t)
	svc.quotas = Quotas{PerHour: 1, PerDay: 50}

	if _, err := svc.Create(context.Background(), validRequest()); err != nil {
		t.Fatalf("first upload: %v", err)
	}
	if _, err := svc.Create(context.Background(), validRequest()); !errors.Is(err, domain.ErrQuotaExceeded) {
		t.Fatalf("expected quota exhaustion, got %v", err)
	}

	*now = now.Add(61 * time.Minute)
	if _, err := svc.Create(context.Background(), validRequest()); err != nil {
		t.Fatalf("quota should have rolled over: %v", err)
	}
}

func TestGetRefreshesCommittedOffset(t *testing.T) {
	svc, _, st, _ := newService(t)
	s, err := svc.Create(context.Background(), validRequest())
	if err != nil {
		t.Fatalf("create: %v", err)
	}

	st.PutObject(s.ObjectName, 40<<20) // client uploaded 40 MiB so far

	got, err := svc.Get(context.Background(), s.SessionID, "user-1")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.ReceivedSize != 40<<20 {
		t.Errorf("received size: got %d, want %d", got.ReceivedSize, 40<<20)
	}
	if got.Status != domain.StatusInProgress {
		t.Errorf("status: got %s, want in_progress", got.Status)
	}
}

// Another user's session must look identical to a missing one — otherwise the
// API confirms which session IDs exist.
func TestGetHidesOtherUsersSessions(t *testing.T) {
	svc, _, _, _ := newService(t)
	s, _ := svc.Create(context.Background(), validRequest())

	if _, err := svc.Get(context.Background(), s.SessionID, "user-2"); !errors.Is(err, domain.ErrSessionNotFound) {
		t.Fatalf("expected ErrSessionNotFound, got %v", err)
	}
}

func TestGetMarksExpiredSessions(t *testing.T) {
	svc, _, _, now := newService(t)
	s, _ := svc.Create(context.Background(), validRequest())

	*now = now.Add(domain.SessionTTL + time.Minute)

	got, err := svc.Get(context.Background(), s.SessionID, "user-1")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Status != domain.StatusExpired {
		t.Errorf("status: got %s, want expired", got.Status)
	}
}

func TestCompleteRequiresMatchingSize(t *testing.T) {
	svc, _, st, _ := newService(t)
	s, _ := svc.Create(context.Background(), validRequest())

	// Client declared 100 MiB but only 60 MiB landed — a truncated file must
	// not enter the transcode pipeline.
	st.PutObject(s.ObjectName, 60<<20)
	if _, err := svc.Complete(context.Background(), s.SessionID, "user-1"); err == nil {
		t.Fatal("expected a size mismatch to be rejected")
	}

	st.PutObject(s.ObjectName, 100<<20)
	done, err := svc.Complete(context.Background(), s.SessionID, "user-1")
	if err != nil {
		t.Fatalf("complete: %v", err)
	}
	if done.Status != domain.StatusCompleted {
		t.Errorf("status: got %s, want completed", done.Status)
	}
}

func TestCompleteIsIdempotent(t *testing.T) {
	svc, _, st, _ := newService(t)
	s, _ := svc.Create(context.Background(), validRequest())
	st.PutObject(s.ObjectName, 100<<20)

	first, err := svc.Complete(context.Background(), s.SessionID, "user-1")
	if err != nil {
		t.Fatalf("first complete: %v", err)
	}
	second, err := svc.Complete(context.Background(), s.SessionID, "user-1")
	if err != nil {
		t.Fatalf("second complete should be a no-op, got %v", err)
	}
	if !first.CompletedAt.Equal(*second.CompletedAt) {
		t.Error("completion timestamp should not move on replay")
	}
}

func TestCompleteFailsWhenObjectMissing(t *testing.T) {
	svc, _, _, _ := newService(t)
	s, _ := svc.Create(context.Background(), validRequest())

	if _, err := svc.Complete(context.Background(), s.SessionID, "user-1"); err == nil {
		t.Fatal("completing an upload whose object does not exist must fail")
	}
}

func TestAbortRemovesStagingObject(t *testing.T) {
	svc, _, st, _ := newService(t)
	s, _ := svc.Create(context.Background(), validRequest())
	st.PutObject(s.ObjectName, 10<<20)

	if err := svc.Abort(context.Background(), s.SessionID, "user-1"); err != nil {
		t.Fatalf("abort: %v", err)
	}
	if _, err := st.Stat(context.Background(), s.ObjectName); !errors.Is(err, storage.ErrObjectNotFound) {
		t.Error("staging object should have been deleted")
	}

	got, _ := svc.Get(context.Background(), s.SessionID, "user-1")
	if got.Status != domain.StatusAborted {
		t.Errorf("status: got %s, want aborted", got.Status)
	}
}

// Aborting after completion would strand an in-progress transcode job.
func TestAbortRejectedAfterCompletion(t *testing.T) {
	svc, _, st, _ := newService(t)
	s, _ := svc.Create(context.Background(), validRequest())
	st.PutObject(s.ObjectName, 100<<20)
	if _, err := svc.Complete(context.Background(), s.SessionID, "user-1"); err != nil {
		t.Fatalf("complete: %v", err)
	}

	if err := svc.Abort(context.Background(), s.SessionID, "user-1"); !errors.Is(err, domain.ErrSessionTerminal) {
		t.Fatalf("expected ErrSessionTerminal, got %v", err)
	}
}

func TestReapExpiredCleansUpAbandonedUploads(t *testing.T) {
	svc, _, st, now := newService(t)
	s, _ := svc.Create(context.Background(), validRequest())
	st.PutObject(s.ObjectName, 5<<20)

	*now = now.Add(domain.SessionTTL + time.Hour)

	n, err := svc.ReapExpired(context.Background(), 10)
	if err != nil {
		t.Fatalf("reap: %v", err)
	}
	if n != 1 {
		t.Fatalf("expected 1 reaped session, got %d", n)
	}
	if _, err := st.Stat(context.Background(), s.ObjectName); !errors.Is(err, storage.ErrObjectNotFound) {
		t.Error("abandoned staging object should have been deleted")
	}
}

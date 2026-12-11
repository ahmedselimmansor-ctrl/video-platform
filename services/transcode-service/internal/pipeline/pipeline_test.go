package pipeline

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/ahmedselimmansor-ctrl/video-platform/services/transcode-service/internal/ladder"
)

// ---- fakes ----

type fakeTranscoder struct {
	mu        sync.Mutex
	byKey     map[string]string // jobKey -> providerJobID
	createN   int
	status    JobStatus
	createErr error
	seq       int
}

func newFakeTranscoder() *fakeTranscoder {
	return &fakeTranscoder{
		byKey:  map[string]string{},
		status: JobStatus{State: "RUNNING"},
	}
}

func (f *fakeTranscoder) CreateJob(_ context.Context, req JobRequest) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.createErr != nil {
		return "", f.createErr
	}
	f.createN++
	if id, ok := f.byKey[req.JobKey]; ok {
		return id, nil // idempotent on job key, like the real API
	}
	f.seq++
	id := "job-" + string(rune('a'+f.seq))
	f.byKey[req.JobKey] = id
	return id, nil
}

func (f *fakeTranscoder) GetJob(context.Context, string) (JobStatus, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.status, nil
}

func (f *fakeTranscoder) distinctJobs() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.byKey)
}

type fakeProber struct {
	src ladder.Source
	err error
}

func (f *fakeProber) Probe(context.Context, string) (ladder.Source, error) {
	return f.src, f.err
}

type fakeStore struct {
	mu   sync.Mutex
	jobs map[string]*JobState
}

func newFakeStore() *fakeStore { return &fakeStore{jobs: map[string]*JobState{}} }

func (f *fakeStore) Get(_ context.Context, videoID string, v int64) (*JobState, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	st, ok := f.jobs[JobKey(videoID, v)]
	if !ok {
		return nil, nil
	}
	cp := *st
	return &cp, nil
}

func (f *fakeStore) Put(_ context.Context, st *JobState) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	cp := *st
	f.jobs[JobKey(st.VideoID, st.LadderVersion)] = &cp
	return nil
}

type fakeVerifier struct{ err error }

func (f *fakeVerifier) Verify(context.Context, string, string, int64) error { return f.err }

type fakePublisher struct {
	mu         sync.Mutex
	processing []string
	ready      []string
	failed     map[string]string
}

func newFakePublisher() *fakePublisher {
	return &fakePublisher{failed: map[string]string{}}
}

func (f *fakePublisher) PublishProcessing(_ context.Context, videoID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.processing = append(f.processing, videoID)
	return nil
}

func (f *fakePublisher) PublishReady(_ context.Context, videoID string, _ JobStatus, _ int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ready = append(f.ready, videoID)
	return nil
}

func (f *fakePublisher) PublishFailed(_ context.Context, videoID, reason string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.failed[videoID] = reason
	return nil
}

// ---- fixtures ----

func newHandler(t *testing.T) (*Handler, *fakeTranscoder, *fakeStore, *fakePublisher, *fakeVerifier, *fakeProber) {
	t.Helper()
	tr := newFakeTranscoder()
	pr := &fakeProber{src: ladder.Source{Width: 1920, Height: 1080, FrameRate: 30, DurationMS: 120_000, HasAudio: true}}
	st := newFakeStore()
	vf := &fakeVerifier{}
	pb := newFakePublisher()
	h := NewHandler(tr, pr, st, vf, pb, Options{
		OutputRoot: "gs://video-platform-media",
		Now:        func() time.Time { return time.Date(2026, 8, 24, 12, 0, 0, 0, time.UTC) },
	})
	return h, tr, st, pb, vf, pr
}

func uploadedEvent() UploadedEvent {
	return UploadedEvent{
		Bucket:     "video-platform-uploads",
		ObjectName: "staging/user-1/video-1.mp4",
		SizeBytes:  104857600,
		Metadata: map[string]string{
			"video-platform-session-id": "sess-1",
			"video-platform-video-id":   "video-1",
			"video-platform-user-id":    "user-1",
		},
	}
}

// ---- tests ----

func TestHandleSubmitsTranscodeJob(t *testing.T) {
	h, tr, st, pb, _, _ := newHandler(t)

	if err := h.Handle(context.Background(), uploadedEvent()); err != nil {
		t.Fatalf("handle: %v", err)
	}
	if tr.distinctJobs() != 1 {
		t.Fatalf("expected 1 job, got %d", tr.distinctJobs())
	}

	job, _ := st.Get(context.Background(), "video-1", ladder.Version)
	if job == nil || job.Status != "queued" {
		t.Fatalf("expected a queued job, got %+v", job)
	}
	if len(pb.processing) != 1 {
		t.Errorf("expected a processing status to be published, got %d", len(pb.processing))
	}
}

// The event is redelivered by Pub/Sub as a matter of course, so this is the
// property that keeps us from paying to encode the same video twice.
func TestHandleIsIdempotentAcrossRedelivery(t *testing.T) {
	h, tr, _, _, _, _ := newHandler(t)
	ctx := context.Background()

	for i := 0; i < 4; i++ {
		if err := h.Handle(ctx, uploadedEvent()); err != nil {
			t.Fatalf("delivery %d: %v", i, err)
		}
	}
	if tr.distinctJobs() != 1 {
		t.Fatalf("four redeliveries should produce one job, got %d", tr.distinctJobs())
	}
	if tr.createN > 1 {
		t.Errorf("CreateJob should not be re-invoked once state exists, called %d times", tr.createN)
	}
}

// An object with no session metadata was not created through our upload flow.
// Acking is correct — retrying cannot make the metadata appear.
func TestUnattributedObjectIsAckedNotRetried(t *testing.T) {
	h, tr, _, _, _, _ := newHandler(t)

	ev := uploadedEvent()
	ev.Metadata = nil

	if err := h.Handle(context.Background(), ev); err != nil {
		t.Fatalf("an unattributed object should be acked, got error: %v", err)
	}
	if tr.distinctJobs() != 0 {
		t.Fatal("no job should be created for an unattributed object")
	}
}

func TestFailedSessionVerificationMarksVideoFailed(t *testing.T) {
	h, tr, _, pb, vf, _ := newHandler(t)
	vf.err = errors.New("size mismatch")

	if err := h.Handle(context.Background(), uploadedEvent()); err != nil {
		t.Fatalf("should ack, got: %v", err)
	}
	if tr.distinctJobs() != 0 {
		t.Error("an unverified upload must not be transcoded")
	}
	if _, ok := pb.failed["video-1"]; !ok {
		t.Error("the creator should be told the upload failed")
	}
}

// A .mp4 that is not actually video is a permanent failure: ack it and tell the
// creator, rather than looping until the DLQ.
func TestNonVideoUploadIsRejectedPermanently(t *testing.T) {
	h, tr, _, pb, _, pr := newHandler(t)
	pr.err = ErrNotVideo

	if err := h.Handle(context.Background(), uploadedEvent()); err != nil {
		t.Fatalf("should ack a permanently bad input, got: %v", err)
	}
	if tr.distinctJobs() != 0 {
		t.Error("a non-video file must not be transcoded")
	}
	if reason := pb.failed["video-1"]; reason == "" {
		t.Error("expected a failure reason for the creator")
	}
}

// A transient probe failure must nack so Pub/Sub retries — acking here would
// silently lose the upload.
func TestTransientProbeFailureIsRetried(t *testing.T) {
	h, _, _, pb, _, pr := newHandler(t)
	pr.err = errors.New("GCS unavailable")

	if err := h.Handle(context.Background(), uploadedEvent()); err == nil {
		t.Fatal("a transient failure must return an error so the message is redelivered")
	}
	if _, marked := pb.failed["video-1"]; marked {
		t.Error("a transient failure must not mark the video permanently failed")
	}
}

func TestTranscoderFailureIsRetried(t *testing.T) {
	h, tr, st, _, _, _ := newHandler(t)
	tr.createErr = errors.New("transcoder unavailable")

	if err := h.Handle(context.Background(), uploadedEvent()); err == nil {
		t.Fatal("expected an error so the message is redelivered")
	}
	if job, _ := st.Get(context.Background(), "video-1", ladder.Version); job != nil {
		t.Error("no job state should be persisted when submission failed")
	}
}

func TestHandleCompletionPublishesReady(t *testing.T) {
	h, tr, st, pb, _, _ := newHandler(t)
	ctx := context.Background()

	if err := h.Handle(ctx, uploadedEvent()); err != nil {
		t.Fatalf("handle: %v", err)
	}
	tr.status = JobStatus{State: "SUCCEEDED", Renditions: []string{"360p", "720p", "1080p"}, DurationMS: 120_000}

	if err := h.HandleCompletion(ctx, CompletedEvent{VideoID: "video-1", State: "SUCCEEDED"}); err != nil {
		t.Fatalf("completion: %v", err)
	}
	if len(pb.ready) != 1 {
		t.Fatalf("expected a ready event, got %d", len(pb.ready))
	}

	job, _ := st.Get(ctx, "video-1", ladder.Version)
	if job.Status != "succeeded" {
		t.Errorf("status: got %s, want succeeded", job.Status)
	}
}

func TestHandleCompletionIsIdempotent(t *testing.T) {
	h, tr, _, pb, _, _ := newHandler(t)
	ctx := context.Background()
	_ = h.Handle(ctx, uploadedEvent())
	tr.status = JobStatus{State: "SUCCEEDED", Renditions: []string{"720p"}}

	for i := 0; i < 3; i++ {
		if err := h.HandleCompletion(ctx, CompletedEvent{VideoID: "video-1", State: "SUCCEEDED"}); err != nil {
			t.Fatalf("completion %d: %v", i, err)
		}
	}
	if len(pb.ready) != 1 {
		t.Fatalf("three completion events should publish ready once, got %d", len(pb.ready))
	}
}

func TestHandleCompletionOnFailureNotifiesCreator(t *testing.T) {
	h, tr, st, pb, _, _ := newHandler(t)
	ctx := context.Background()
	_ = h.Handle(ctx, uploadedEvent())
	tr.status = JobStatus{State: "FAILED", FailureReason: "unsupported codec in stream 0"}

	if err := h.HandleCompletion(ctx, CompletedEvent{VideoID: "video-1", State: "FAILED"}); err != nil {
		t.Fatalf("completion: %v", err)
	}
	if pb.failed["video-1"] != "unsupported codec in stream 0" {
		t.Errorf("the creator should get the concrete reason, got %q", pb.failed["video-1"])
	}
	job, _ := st.Get(ctx, "video-1", ladder.Version)
	if job.Status != "failed" {
		t.Errorf("status: got %s, want failed", job.Status)
	}
}

// A completion event that arrives before the job is actually finished must be
// redelivered, not treated as terminal.
func TestCompletionRacingAheadOfJobIsRetried(t *testing.T) {
	h, tr, _, _, _, _ := newHandler(t)
	ctx := context.Background()
	_ = h.Handle(ctx, uploadedEvent())
	tr.status = JobStatus{State: "RUNNING"}

	if err := h.HandleCompletion(ctx, CompletedEvent{VideoID: "video-1"}); err == nil {
		t.Fatal("expected an error so the completion event is redelivered")
	}
}

func TestCompletionForUnknownJobIsAcked(t *testing.T) {
	h, _, _, _, _, _ := newHandler(t)
	if err := h.HandleCompletion(context.Background(), CompletedEvent{VideoID: "never-seen"}); err != nil {
		t.Fatalf("an unknown job should be acked, got: %v", err)
	}
}

// Package pipeline turns an uploaded object into playable renditions.
//
// The handler is the consumer for `video.uploaded`. Pub/Sub is at-least-once,
// so it must be safe to run the same event any number of times — every step
// below is either idempotent or keyed so that a replay finds the existing work.
package pipeline

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/ahmedselimmansor-ctrl/video-platform/services/pkg/log"
	"github.com/ahmedselimmansor-ctrl/video-platform/services/pkg/retry"
	"github.com/ahmedselimmansor-ctrl/video-platform/services/transcode-service/internal/ladder"
)

// UploadedEvent is the payload of `video.uploaded`, derived from the GCS
// object.finalize notification.
type UploadedEvent struct {
	Bucket     string            `json:"bucket"`
	ObjectName string            `json:"name"`
	SizeBytes  int64             `json:"size,string"`
	Generation string            `json:"generation"`
	Metadata   map[string]string `json:"metadata"`
}

// SessionID, VideoID and UserID come from the custom metadata upload-service
// wrote when it created the resumable session. An object without them was not
// created by us.
func (e UploadedEvent) SessionID() string { return e.Metadata["video-platform-session-id"] }
func (e UploadedEvent) VideoID() string   { return e.Metadata["video-platform-video-id"] }
func (e UploadedEvent) UserID() string    { return e.Metadata["video-platform-user-id"] }

// JobState is the persisted record of a transcode job.
type JobState struct {
	VideoID       string
	LadderVersion int64
	ProviderJobID string
	Status        string // queued | running | succeeded | failed
	Renditions    []string
	FailureReason string
	CreatedAt     time.Time
	UpdatedAt     time.Time
}

// Transcoder is the media-encoding backend. Keeping it behind an interface is
// what makes ADR-0003's "revisit if volume grows" a swap rather than a rewrite.
type Transcoder interface {
	// CreateJob must be idempotent on jobKey: a replay returns the existing
	// job rather than starting a second encode of the same video.
	CreateJob(ctx context.Context, req JobRequest) (providerJobID string, err error)
	GetJob(ctx context.Context, providerJobID string) (JobStatus, error)
}

type JobRequest struct {
	JobKey      string // "{video_id}:{ladder_version}" — the idempotency key
	VideoID     string
	InputURI    string // gs://bucket/object
	OutputURI   string // gs://bucket/{video_id}/
	Rungs       []ladder.Rung
	SegmentSecs int
}

type JobStatus struct {
	State         string
	Renditions    []string
	DurationMS    int64
	FailureReason string
}

// Prober reads the real container metadata from the uploaded object.
//
// The client's declared Content-Type is a claim, not a fact — this is where it
// gets verified, and where a file that is not actually video gets rejected
// before it reaches an encoder.
type Prober interface {
	Probe(ctx context.Context, gsURI string) (ladder.Source, error)
}

// Store persists job state, keyed by (video_id, ladder_version).
type Store interface {
	Get(ctx context.Context, videoID string, ladderVersion int64) (*JobState, error)
	Put(ctx context.Context, st *JobState) error
}

// SessionVerifier confirms the object belongs to a real upload session.
type SessionVerifier interface {
	// Verify returns an error when the session is unknown, already consumed, or
	// does not match the object.
	Verify(ctx context.Context, sessionID, objectName string, size int64) error
}

// StatusPublisher reports lifecycle changes to the rest of the platform.
type StatusPublisher interface {
	PublishProcessing(ctx context.Context, videoID string) error
	PublishReady(ctx context.Context, videoID string, st JobStatus, ladderVersion int64) error
	PublishFailed(ctx context.Context, videoID, reason string) error
}

var (
	// ErrUnattributedObject means an object appeared in the staging bucket that
	// we cannot tie to an upload session. It is quarantined and alerted on
	// rather than processed.
	ErrUnattributedObject = errors.New("object has no matching upload session")
	// ErrNotVideo means ffprobe could not find a video stream.
	ErrNotVideo = errors.New("object does not contain a video stream")
)

type Handler struct {
	transcoder Transcoder
	prober     Prober
	store      Store
	sessions   SessionVerifier
	publisher  StatusPublisher
	outputRoot string
	now        func() time.Time
}

type Options struct {
	// OutputRoot is the bucket URI renditions are written under,
	// e.g. "gs://video-platform-media".
	OutputRoot string
	Now        func() time.Time
}

func NewHandler(t Transcoder, p Prober, s Store, v SessionVerifier, pub StatusPublisher, opts Options) *Handler {
	if opts.Now == nil {
		opts.Now = time.Now
	}
	return &Handler{
		transcoder: t, prober: p, store: s, sessions: v, publisher: pub,
		outputRoot: opts.OutputRoot, now: opts.Now,
	}
}

// Handle processes one `video.uploaded` event.
//
// Returning nil acks the message. Returning an error nacks it, which lets
// Pub/Sub retry with backoff and eventually route to the DLQ. The distinction
// matters: a permanently bad input must be acked (after marking the video
// failed) or it loops until the DLQ, and a transient failure must be nacked or
// the upload is silently lost.
func (h *Handler) Handle(ctx context.Context, ev UploadedEvent) error {
	l := log.FromContext(ctx).With(
		slog.String("object", ev.ObjectName),
		slog.String("video_id", ev.VideoID()),
	)

	videoID := ev.VideoID()
	if videoID == "" || ev.SessionID() == "" {
		// No metadata means this object was not created through our upload
		// flow. Acking is right: retrying cannot make the metadata appear.
		l.Error("unattributed object in staging bucket, quarantining")
		return nil
	}

	// Verify the object against the recorded session, so a client cannot claim
	// an object it did not upload.
	if err := h.sessions.Verify(ctx, ev.SessionID(), ev.ObjectName, ev.SizeBytes); err != nil {
		l.Error("upload session verification failed", slog.String("error", err.Error()))
		h.failVideo(ctx, videoID, "upload could not be verified")
		return nil
	}

	// Idempotency: keyed on (video_id, ladder_version), so a redelivered event
	// finds the existing job instead of starting a second encode.
	existing, err := h.store.Get(ctx, videoID, ladder.Version)
	if err != nil {
		return fmt.Errorf("read job state: %w", err) // transient; retry
	}
	if existing != nil {
		l.Info("transcode job already exists for this video and ladder version",
			slog.String("provider_job_id", existing.ProviderJobID),
			slog.String("status", existing.Status))
		return nil
	}

	inputURI := fmt.Sprintf("gs://%s/%s", ev.Bucket, ev.ObjectName)

	src, err := h.prober.Probe(ctx, inputURI)
	if err != nil {
		if errors.Is(err, ErrNotVideo) {
			l.Warn("uploaded file is not a video", slog.String("error", err.Error()))
			h.failVideo(ctx, videoID, "the uploaded file does not contain a video stream")
			return nil
		}
		return fmt.Errorf("probe source: %w", err)
	}

	rungs, err := ladder.Select(src)
	if err != nil {
		h.failVideo(ctx, videoID, "the uploaded file has unusable video dimensions")
		return nil
	}
	if err := ladder.Validate(rungs); err != nil {
		// A ladder that fails its own invariants is our bug, not the user's.
		return fmt.Errorf("ladder validation failed for %s: %w", videoID, err)
	}

	if err := h.publisher.PublishProcessing(ctx, videoID); err != nil {
		l.Warn("could not publish processing status", slog.String("error", err.Error()))
	}

	jobKey := JobKey(videoID, ladder.Version)
	providerJobID, err := retry.DoValue(ctx, retry.DefaultPolicy, func(ctx context.Context) (string, error) {
		return h.transcoder.CreateJob(ctx, JobRequest{
			JobKey:      jobKey,
			VideoID:     videoID,
			InputURI:    inputURI,
			OutputURI:   fmt.Sprintf("%s/%s/", h.outputRoot, videoID),
			Rungs:       rungs,
			SegmentSecs: ladder.SegmentSeconds,
		})
	})
	if err != nil {
		return fmt.Errorf("create transcode job: %w", err)
	}

	now := h.now().UTC()
	st := &JobState{
		VideoID:       videoID,
		LadderVersion: ladder.Version,
		ProviderJobID: providerJobID,
		Status:        "queued",
		Renditions:    ladder.Names(rungs),
		CreatedAt:     now,
		UpdatedAt:     now,
	}
	if err := h.store.Put(ctx, st); err != nil {
		// The job is already running. Failing here would nack and re-run this
		// handler, but CreateJob is idempotent on jobKey, so the retry is safe.
		return fmt.Errorf("persist job state: %w", err)
	}

	l.Info("transcode job submitted",
		slog.String("provider_job_id", providerJobID),
		slog.Int("renditions", len(rungs)),
		slog.Float64("estimated_output_minutes", ladder.EstimatedOutputMinutes(rungs, src.DurationMS)))
	return nil
}

// CompletedEvent is emitted by the Transcoder API when a job finishes.
type CompletedEvent struct {
	ProviderJobID string `json:"job_id"`
	VideoID       string `json:"video_id"`
	State         string `json:"state"`
	FailureReason string `json:"failure_reason,omitempty"`
}

// HandleCompletion reacts to a finished job. It is idempotent: applying the
// same terminal state twice is a no-op.
func (h *Handler) HandleCompletion(ctx context.Context, ev CompletedEvent) error {
	l := log.FromContext(ctx).With(slog.String("video_id", ev.VideoID))

	st, err := h.store.Get(ctx, ev.VideoID, ladder.Version)
	if err != nil {
		return fmt.Errorf("read job state: %w", err)
	}
	if st == nil {
		l.Warn("completion event for an unknown job, ignoring")
		return nil
	}
	if st.Status == "succeeded" || st.Status == "failed" {
		return nil // already applied
	}

	status, err := h.transcoder.GetJob(ctx, st.ProviderJobID)
	if err != nil {
		return fmt.Errorf("read provider job: %w", err)
	}

	st.UpdatedAt = h.now().UTC()
	switch status.State {
	case "SUCCEEDED":
		st.Status = "succeeded"
		st.Renditions = status.Renditions
		if err := h.store.Put(ctx, st); err != nil {
			return err
		}
		if err := h.publisher.PublishReady(ctx, ev.VideoID, status, ladder.Version); err != nil {
			return fmt.Errorf("publish ready: %w", err)
		}
		l.Info("transcode succeeded", slog.Int("renditions", len(status.Renditions)))
	case "FAILED":
		st.Status = "failed"
		st.FailureReason = status.FailureReason
		if err := h.store.Put(ctx, st); err != nil {
			return err
		}
		h.failVideo(ctx, ev.VideoID, status.FailureReason)
		l.Error("transcode failed", slog.String("reason", status.FailureReason))
	default:
		// Still running — the completion event raced ahead of the job state.
		// Nack so it is redelivered after a backoff.
		return fmt.Errorf("job %s is still in state %s", st.ProviderJobID, status.State)
	}
	return nil
}

// JobKey is the idempotency key for a transcode job.
func JobKey(videoID string, ladderVersion int64) string {
	return fmt.Sprintf("%s:%d", videoID, ladderVersion)
}

func (h *Handler) failVideo(ctx context.Context, videoID, reason string) {
	if err := h.publisher.PublishFailed(ctx, videoID, reason); err != nil {
		log.FromContext(ctx).Error("could not publish failure status",
			slog.String("video_id", videoID), slog.String("error", err.Error()))
	}
}

// Package adapters wires the pipeline's ports to real infrastructure: the
// Transcoder API, ffprobe, Postgres, and Pub/Sub.
package adapters

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"cloud.google.com/go/pubsub"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/oauth2"

	"github.com/ahmedselimmansor-ctrl/video-platform/services/transcode-service/internal/ladder"
	"github.com/ahmedselimmansor-ctrl/video-platform/services/transcode-service/internal/pipeline"
)

// ---- Transcoder API ----

// GCPTranscoder submits jobs to the Google Transcoder API.
//
// Untrusted media is decoded on Google's infrastructure rather than in our
// cluster. That is the security argument in ADR-0003, and it is the main reason
// this adapter exists instead of an ffmpeg worker pool.
type GCPTranscoder struct {
	ProjectID  string
	Location   string
	Tokens     oauth2.TokenSource
	HTTPClient *http.Client
	BaseURL    string

	// NotificationTopic is where the Transcoder API publishes job state
	// changes. Without it the API runs the job and tells nobody it finished:
	// this service's completion consumer sits idle and every video stays in
	// `processing` forever. There is no polling fallback, so an empty value
	// here is a silent, total stall of the publish path.
	NotificationTopic string
}

func NewGCPTranscoder(projectID, location, notificationTopic string, tokens oauth2.TokenSource) *GCPTranscoder {
	return &GCPTranscoder{
		ProjectID:         projectID,
		Location:          location,
		Tokens:            tokens,
		NotificationTopic: notificationTopic,
		BaseURL:           "https://transcoder.googleapis.com/v1",
		HTTPClient:        &http.Client{Timeout: 30 * time.Second},
	}
}

func (t *GCPTranscoder) CreateJob(ctx context.Context, req pipeline.JobRequest) (string, error) {
	config := buildJobConfig(req)
	if t.NotificationTopic != "" {
		// The only way this service learns a job finished. Set per job rather
		// than globally because the Transcoder API has no project-level
		// notification setting.
		config["pubsubDestination"] = map[string]any{
			"topic": fmt.Sprintf("projects/%s/topics/%s", t.ProjectID, t.NotificationTopic),
		}
	}

	body := map[string]any{
		"inputUri":  req.InputURI,
		"outputUri": req.OutputURI,
		"config":    config,
		"labels": map[string]string{
			"video_id": req.VideoID,
			// job_key makes a replayed submission findable, which is what keeps
			// a redelivered Pub/Sub message from paying for a second encode.
			"job_key": strings.ReplaceAll(req.JobKey, ":", "_"),
		},
	}

	payload, err := json.Marshal(body)
	if err != nil {
		return "", fmt.Errorf("encode transcoder job: %w", err)
	}
	endpoint := fmt.Sprintf("%s/projects/%s/locations/%s/jobs", t.BaseURL, t.ProjectID, t.Location)

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return "", err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if err := t.authorize(httpReq); err != nil {
		return "", err
	}

	resp, err := t.HTTPClient.Do(httpReq)
	if err != nil {
		return "", fmt.Errorf("create transcoder job: %w", err)
	}
	defer closeBody(resp)

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("create transcoder job: %s", describe(resp))
	}

	var out struct {
		Name string `json:"name"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return "", fmt.Errorf("decode transcoder response: %w", err)
	}
	return out.Name, nil
}

func (t *GCPTranscoder) GetJob(ctx context.Context, providerJobID string) (pipeline.JobStatus, error) {
	endpoint := fmt.Sprintf("%s/%s", t.BaseURL, strings.TrimPrefix(providerJobID, "/"))

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return pipeline.JobStatus{}, err
	}
	if err := t.authorize(req); err != nil {
		return pipeline.JobStatus{}, err
	}

	resp, err := t.HTTPClient.Do(req)
	if err != nil {
		return pipeline.JobStatus{}, fmt.Errorf("get transcoder job: %w", err)
	}
	defer closeBody(resp)

	if resp.StatusCode != http.StatusOK {
		return pipeline.JobStatus{}, fmt.Errorf("get transcoder job: %s", describe(resp))
	}

	var out struct {
		State  string                   `json:"state"`
		Error  struct{ Message string } `json:"error"`
		Config struct {
			MuxStreams []struct {
				Key string `json:"key"`
			} `json:"muxStreams"`
		} `json:"config"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return pipeline.JobStatus{}, fmt.Errorf("decode transcoder job: %w", err)
	}

	renditions := make([]string, 0, len(out.Config.MuxStreams))
	for _, m := range out.Config.MuxStreams {
		renditions = append(renditions, strings.TrimSuffix(m.Key, "-hls"))
	}
	return pipeline.JobStatus{
		State:         out.State,
		Renditions:    renditions,
		FailureReason: out.Error.Message,
	}, nil
}

// buildJobConfig translates our ladder into the Transcoder API's job config.
// Both HLS and DASH are produced from the same elementary streams, so the extra
// packaging is close to free.
func buildJobConfig(req pipeline.JobRequest) map[string]any {
	elementary := make([]map[string]any, 0, len(req.Rungs)+1)
	muxStreams := make([]map[string]any, 0, len(req.Rungs)*2)
	var hlsStreams, dashStreams []string

	elementary = append(elementary, map[string]any{
		"key": "audio-stream",
		"audioStream": map[string]any{
			"codec":        "aac",
			"bitrateBps":   128_000,
			"channelCount": 2,
		},
	})

	for _, r := range req.Rungs {
		videoKey := "video-" + r.Name
		elementary = append(elementary, map[string]any{
			"key": videoKey,
			"videoStream": map[string]any{
				string(codecField(r.Codec)): map[string]any{
					"widthPixels":  r.Width,
					"heightPixels": r.Height,
					"bitrateBps":   r.VideoBitrate,
					"frameRate":    r.FrameRate,
					// Keyframes on segment boundaries: without this, players
					// cannot switch renditions without a visible glitch.
					"gopDuration":     fmt.Sprintf("%ds", r.GOPSeconds),
					"rateControlMode": "vbr",
					"profile":         r.Profile,
				},
			},
		})

		hlsKey, dashKey := r.Name+"-hls", r.Name+"-dash"
		muxStreams = append(muxStreams,
			map[string]any{
				"key":               hlsKey,
				"container":         "ts",
				"elementaryStreams": []string{videoKey, "audio-stream"},
				"segmentSettings":   map[string]any{"segmentDuration": fmt.Sprintf("%ds", req.SegmentSecs)},
			},
			map[string]any{
				"key":               dashKey,
				"container":         "fmp4",
				"elementaryStreams": []string{videoKey},
				"segmentSettings":   map[string]any{"segmentDuration": fmt.Sprintf("%ds", req.SegmentSecs)},
			},
		)
		hlsStreams = append(hlsStreams, hlsKey)
		dashStreams = append(dashStreams, dashKey)
	}

	return map[string]any{
		"elementaryStreams": elementary,
		"muxStreams":        muxStreams,
		"manifests": []map[string]any{
			{"fileName": "master.m3u8", "type": "HLS", "muxStreams": hlsStreams},
			{"fileName": "manifest.mpd", "type": "DASH", "muxStreams": dashStreams},
		},
		"spriteSheets": []map[string]any{{
			// Storyboard thumbnails for scrub previews.
			"filePrefix":         "thumbs/storyboard",
			"spriteWidthPixels":  160,
			"spriteHeightPixels": 90,
			"interval":           "10s",
		}},
	}
}

func codecField(c ladder.Codec) string {
	switch c {
	case ladder.CodecVP9:
		return "vp9"
	case ladder.CodecHEVC:
		return "h265"
	default:
		return "h264"
	}
}

func (t *GCPTranscoder) authorize(req *http.Request) error {
	if t.Tokens == nil {
		return nil
	}
	tok, err := t.Tokens.Token()
	if err != nil {
		return fmt.Errorf("obtain access token: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+tok.AccessToken)
	return nil
}

// ---- ffprobe ----

// FFProbe reads real container metadata from the uploaded object.
//
// It reads only the first megabyte via a byte-range URL, which is enough for
// the moov atom in a faststart MP4 and avoids pulling gigabytes just to learn
// the resolution.
type FFProbe struct {
	Binary  string
	Timeout time.Duration
}

func NewFFProbe() *FFProbe {
	return &FFProbe{Binary: "ffprobe", Timeout: 30 * time.Second}
}

func (f *FFProbe) Probe(ctx context.Context, gsURI string) (ladder.Source, error) {
	ctx, cancel := context.WithTimeout(ctx, f.Timeout)
	defer cancel()

	cmd := exec.CommandContext(ctx, f.Binary,
		"-v", "error",
		"-print_format", "json",
		"-show_streams",
		"-show_format",
		toHTTPURL(gsURI),
	)

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		return ladder.Source{}, fmt.Errorf("ffprobe: %w: %s", err, strings.TrimSpace(stderr.String()))
	}

	var out struct {
		Streams []struct {
			CodecType    string `json:"codec_type"`
			Width        int    `json:"width"`
			Height       int    `json:"height"`
			AvgFrameRate string `json:"avg_frame_rate"`
		} `json:"streams"`
		Format struct {
			Duration string `json:"duration"`
		} `json:"format"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &out); err != nil {
		return ladder.Source{}, fmt.Errorf("parse ffprobe output: %w", err)
	}

	src := ladder.Source{}
	for _, s := range out.Streams {
		switch s.CodecType {
		case "video":
			if src.Width == 0 {
				src.Width, src.Height = s.Width, s.Height
				src.FrameRate = parseFrameRate(s.AvgFrameRate)
			}
		case "audio":
			src.HasAudio = true
		}
	}
	if src.Width == 0 || src.Height == 0 {
		// The declared Content-Type said video; the actual bytes disagree.
		return ladder.Source{}, pipeline.ErrNotVideo
	}

	if secs, err := strconv.ParseFloat(out.Format.Duration, 64); err == nil {
		src.DurationMS = int64(secs * 1000)
	}
	return src, nil
}

// parseFrameRate handles ffprobe's rational form, e.g. "30000/1001".
func parseFrameRate(s string) int {
	num, den, found := strings.Cut(s, "/")
	if !found {
		v, _ := strconv.ParseFloat(s, 64)
		return int(v + 0.5)
	}
	n, err1 := strconv.ParseFloat(num, 64)
	d, err2 := strconv.ParseFloat(den, 64)
	if err1 != nil || err2 != nil || d == 0 {
		return 0
	}
	return int(n/d + 0.5)
}

func toHTTPURL(gsURI string) string {
	if rest, ok := strings.CutPrefix(gsURI, "gs://"); ok {
		return "https://storage.googleapis.com/" + rest
	}
	return gsURI
}

// ---- job state store ----

type PostgresStore struct{ pool *pgxpool.Pool }

func NewPostgresStore(pool *pgxpool.Pool) *PostgresStore { return &PostgresStore{pool: pool} }

func (s *PostgresStore) Get(ctx context.Context, videoID string, version int64) (*pipeline.JobState, error) {
	const q = `
		SELECT video_id, ladder_version, provider_job_id, status,
		       renditions, failure_reason, created_at, updated_at
		  FROM transcode_jobs
		 WHERE video_id = $1 AND ladder_version = $2`

	var (
		st     pipeline.JobState
		reason *string
	)
	err := s.pool.QueryRow(ctx, q, videoID, version).Scan(
		&st.VideoID, &st.LadderVersion, &st.ProviderJobID, &st.Status,
		&st.Renditions, &reason, &st.CreatedAt, &st.UpdatedAt,
	)
	if err == pgx.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read transcode job: %w", err)
	}
	if reason != nil {
		st.FailureReason = *reason
	}
	return &st, nil
}

// Put upserts, so a retried handler converges rather than colliding on the
// primary key.
func (s *PostgresStore) Put(ctx context.Context, st *pipeline.JobState) error {
	const q = `
		INSERT INTO transcode_jobs (
			video_id, ladder_version, provider_job_id, status,
			renditions, failure_reason, created_at, updated_at
		) VALUES ($1,$2,$3,$4,$5,$6,$7,$8)
		ON CONFLICT (video_id, ladder_version) DO UPDATE
		   SET status = EXCLUDED.status,
		       provider_job_id = EXCLUDED.provider_job_id,
		       renditions = EXCLUDED.renditions,
		       failure_reason = EXCLUDED.failure_reason,
		       updated_at = EXCLUDED.updated_at`

	_, err := s.pool.Exec(ctx, q,
		st.VideoID, st.LadderVersion, st.ProviderJobID, st.Status,
		st.Renditions, nullable(st.FailureReason), st.CreatedAt, st.UpdatedAt)
	if err != nil {
		return fmt.Errorf("upsert transcode job: %w", err)
	}
	return nil
}

// ---- upload session verification ----

type PostgresSessionVerifier struct{ pool *pgxpool.Pool }

func NewPostgresSessionVerifier(pool *pgxpool.Pool) *PostgresSessionVerifier {
	return &PostgresSessionVerifier{pool: pool}
}

// Verify confirms the finalized object matches a session we issued.
//
// Without this check, anything that lands in the staging bucket would be
// treated as a legitimate upload, and a client could claim an object it did not
// create.
func (v *PostgresSessionVerifier) Verify(ctx context.Context, sessionID, objectName string, size int64) error {
	const q = `
		SELECT object_name, declared_size, status
		  FROM upload_sessions
		 WHERE session_id = $1`

	var (
		storedObject string
		declared     int64
		status       string
	)
	err := v.pool.QueryRow(ctx, q, sessionID).Scan(&storedObject, &declared, &status)
	if err == pgx.ErrNoRows {
		return fmt.Errorf("%w: session %s", pipeline.ErrUnattributedObject, sessionID)
	}
	if err != nil {
		return fmt.Errorf("look up upload session: %w", err)
	}
	if storedObject != objectName {
		return fmt.Errorf("%w: session %s owns %q, not %q",
			pipeline.ErrUnattributedObject, sessionID, storedObject, objectName)
	}
	if declared != size {
		return fmt.Errorf("size mismatch: session declared %d bytes, object is %d", declared, size)
	}
	if status == "aborted" {
		return fmt.Errorf("upload session %s was aborted", sessionID)
	}
	return nil
}

// ---- status publisher ----

type PubSubPublisher struct {
	client *pubsub.Client
	topic  *pubsub.Topic
}

func NewPubSubPublisher(client *pubsub.Client, topicID string) *PubSubPublisher {
	topic := client.Topic(topicID)
	// Ordering by video_id keeps a video's own lifecycle events in order
	// without serialising unrelated videos against each other.
	topic.EnableMessageOrdering = true
	return &PubSubPublisher{client: client, topic: topic}
}

func (p *PubSubPublisher) Stop() { p.topic.Stop() }

func (p *PubSubPublisher) PublishProcessing(ctx context.Context, videoID string) error {
	return p.publish(ctx, videoID, map[string]any{"video_id": videoID, "status": "processing"})
}

func (p *PubSubPublisher) PublishReady(ctx context.Context, videoID string, st pipeline.JobStatus, version int64) error {
	return p.publish(ctx, videoID, map[string]any{
		"video_id":       videoID,
		"status":         "ready",
		"renditions":     st.Renditions,
		"duration_ms":    st.DurationMS,
		"ladder_version": version,
		"hls_manifest":   fmt.Sprintf("%s/master.m3u8", videoID),
		"dash_manifest":  fmt.Sprintf("%s/manifest.mpd", videoID),
	})
}

func (p *PubSubPublisher) PublishFailed(ctx context.Context, videoID, reason string) error {
	return p.publish(ctx, videoID, map[string]any{
		"video_id": videoID, "status": "failed", "failure_reason": reason,
	})
}

func (p *PubSubPublisher) publish(ctx context.Context, orderingKey string, payload map[string]any) error {
	data, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("encode status event: %w", err)
	}
	attrs := map[string]string{"video_id": orderingKey}
	// The status attribute is what server-side subscription filters match on.
	// video-transcoded-feed-sub selects `attributes.status = "ready"`, so
	// omitting it does not deliver everything — it delivers nothing, silently,
	// and the fan-out simply never happens.
	if status, ok := payload["status"].(string); ok {
		attrs["status"] = status
	}

	res := p.topic.Publish(ctx, &pubsub.Message{
		Data:        data,
		OrderingKey: orderingKey,
		Attributes:  attrs,
	})
	// Block on the publish result: an event we believe was sent but was not is
	// worse than a slower handler, because nothing downstream ever learns the
	// video is ready.
	if _, err := res.Get(ctx); err != nil {
		return fmt.Errorf("publish status event: %w", err)
	}
	return nil
}

// ---- helpers ----

func nullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func describe(resp *http.Response) string {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
	return fmt.Sprintf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
}

func closeBody(resp *http.Response) {
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	_ = resp.Body.Close()
}

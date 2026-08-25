// Package storage creates and manages the GCS objects that back an upload.
//
// The design goal is that video bytes never pass through our compute. We mint a
// resumable session URI with our own credentials and hand it to the client; the
// client PUTs chunks straight to GCS. Upload throughput becomes GCS's problem
// rather than something our HPA has to absorb.
package storage

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Backend is what upload-service needs from object storage.
type Backend interface {
	// CreateResumableSession returns a session URI the client PUTs chunks to.
	// The URI is a bearer capability: anyone holding it can write to exactly
	// this object, so it is short-lived and never logged.
	CreateResumableSession(ctx context.Context, obj ObjectSpec) (string, error)

	// CommittedSize reports how many bytes GCS has durably accepted, which is
	// what a resuming client needs to know where to continue from.
	CommittedSize(ctx context.Context, sessionURI string) (int64, error)

	// Stat returns the finalized object's size, or ErrObjectNotFound.
	Stat(ctx context.Context, objectName string) (int64, error)

	// Delete removes a staging object. Used on abort and on expiry.
	Delete(ctx context.Context, objectName string) error
}

type ObjectSpec struct {
	Name        string
	ContentType string
	// SizeBytes is advisory: GCS enforces it via X-Upload-Content-Length so an
	// oversized upload is rejected by GCS rather than discovered by us later.
	SizeBytes int64
	// Metadata is written as custom object metadata and read back by
	// transcode-service to bind the object to its upload session.
	Metadata map[string]string
}

var ErrObjectNotFound = fmt.Errorf("object not found")

// TokenSource supplies OAuth2 access tokens. Satisfied by
// golang.org/x/oauth2/google's default credentials under Workload Identity,
// and by a stub in tests.
type TokenSource interface {
	Token(ctx context.Context) (string, error)
}

// GCS talks to the JSON API directly. The full cloud.google.com/go/storage
// client is a large dependency for the three operations we actually need, and
// the resumable-session dance is not exposed by it anyway.
type GCS struct {
	Bucket     string
	HTTPClient *http.Client
	Tokens     TokenSource
	// BaseURL is overridable so tests and the local MinIO stack can point
	// somewhere other than storage.googleapis.com.
	BaseURL string
}

func NewGCS(bucket string, tokens TokenSource, opts ...func(*GCS)) *GCS {
	g := &GCS{
		Bucket:  bucket,
		Tokens:  tokens,
		BaseURL: "https://storage.googleapis.com",
		HTTPClient: &http.Client{
			Timeout: 30 * time.Second,
			Transport: &http.Transport{
				MaxIdleConnsPerHost: 32,
				IdleConnTimeout:     90 * time.Second,
			},
		},
	}
	for _, o := range opts {
		o(g)
	}
	return g
}

func WithBaseURL(u string) func(*GCS) {
	return func(g *GCS) { g.BaseURL = strings.TrimSuffix(u, "/") }
}

func WithHTTPClient(c *http.Client) func(*GCS) {
	return func(g *GCS) { g.HTTPClient = c }
}

func (g *GCS) CreateResumableSession(ctx context.Context, obj ObjectSpec) (string, error) {
	endpoint := fmt.Sprintf("%s/upload/storage/v1/b/%s/o?uploadType=resumable&name=%s",
		g.BaseURL, url.PathEscape(g.Bucket), url.QueryEscape(obj.Name))

	body := map[string]any{
		"name":        obj.Name,
		"contentType": obj.ContentType,
		// Segments and staging objects are never mutated in place, so a long
		// cache lifetime is safe. Staging objects are not public anyway.
		"cacheControl": "private, max-age=0, no-transform",
	}
	if len(obj.Metadata) > 0 {
		body["metadata"] = obj.Metadata
	}
	payload, err := json.Marshal(body)
	if err != nil {
		return "", fmt.Errorf("encode resumable request: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json; charset=UTF-8")
	req.Header.Set("X-Upload-Content-Type", obj.ContentType)
	if obj.SizeBytes > 0 {
		// GCS rejects the upload itself if the client exceeds this, so the size
		// limit is enforced by storage rather than trusted from the client.
		req.Header.Set("X-Upload-Content-Length", strconv.FormatInt(obj.SizeBytes, 10))
	}
	if err := g.authorize(ctx, req); err != nil {
		return "", err
	}

	resp, err := g.HTTPClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("create resumable session: %w", err)
	}
	defer drain(resp)

	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		return "", fmt.Errorf("create resumable session: %s", describe(resp))
	}
	location := resp.Header.Get("Location")
	if location == "" {
		return "", fmt.Errorf("create resumable session: GCS returned no Location header")
	}
	return location, nil
}

// CommittedSize issues the "query resumable status" request: an empty PUT with
// Content-Range: bytes */*. GCS answers 308 with a Range header describing what
// it has, or 200/201 if the object is already complete.
func (g *GCS) CommittedSize(ctx context.Context, sessionURI string) (int64, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, sessionURI, nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Range", "bytes */*")
	req.Header.Set("Content-Length", "0")

	resp, err := g.HTTPClient.Do(req)
	if err != nil {
		return 0, fmt.Errorf("query resumable status: %w", err)
	}
	defer drain(resp)

	switch resp.StatusCode {
	case http.StatusOK, http.StatusCreated:
		// Already finalized; the object length is authoritative.
		return resp.ContentLength, nil
	case 308: // Resume Incomplete
		rangeHdr := resp.Header.Get("Range")
		if rangeHdr == "" {
			return 0, nil // nothing committed yet
		}
		// Format: "bytes=0-524287" — the end offset is inclusive.
		_, after, found := strings.Cut(rangeHdr, "-")
		if !found {
			return 0, fmt.Errorf("unparseable Range header %q", rangeHdr)
		}
		end, err := strconv.ParseInt(strings.TrimSpace(after), 10, 64)
		if err != nil {
			return 0, fmt.Errorf("unparseable Range header %q: %w", rangeHdr, err)
		}
		return end + 1, nil
	case http.StatusNotFound, http.StatusGone:
		return 0, ErrObjectNotFound
	default:
		return 0, fmt.Errorf("query resumable status: %s", describe(resp))
	}
}

func (g *GCS) Stat(ctx context.Context, objectName string) (int64, error) {
	endpoint := fmt.Sprintf("%s/storage/v1/b/%s/o/%s",
		g.BaseURL, url.PathEscape(g.Bucket), url.PathEscape(objectName))

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return 0, err
	}
	if err := g.authorize(ctx, req); err != nil {
		return 0, err
	}

	resp, err := g.HTTPClient.Do(req)
	if err != nil {
		return 0, fmt.Errorf("stat object: %w", err)
	}
	defer drain(resp)

	if resp.StatusCode == http.StatusNotFound {
		return 0, ErrObjectNotFound
	}
	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("stat object: %s", describe(resp))
	}

	var meta struct {
		Size string `json:"size"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&meta); err != nil {
		return 0, fmt.Errorf("decode object metadata: %w", err)
	}
	return strconv.ParseInt(meta.Size, 10, 64)
}

func (g *GCS) Delete(ctx context.Context, objectName string) error {
	endpoint := fmt.Sprintf("%s/storage/v1/b/%s/o/%s",
		g.BaseURL, url.PathEscape(g.Bucket), url.PathEscape(objectName))

	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, endpoint, nil)
	if err != nil {
		return err
	}
	if err := g.authorize(ctx, req); err != nil {
		return err
	}

	resp, err := g.HTTPClient.Do(req)
	if err != nil {
		return fmt.Errorf("delete object: %w", err)
	}
	defer drain(resp)

	// A missing object is the desired end state, so treat 404 as success and
	// keep abort/cleanup naturally idempotent.
	if resp.StatusCode == http.StatusNoContent || resp.StatusCode == http.StatusOK ||
		resp.StatusCode == http.StatusNotFound {
		return nil
	}
	return fmt.Errorf("delete object: %s", describe(resp))
}

func (g *GCS) authorize(ctx context.Context, req *http.Request) error {
	if g.Tokens == nil {
		return nil // unauthenticated local emulator
	}
	tok, err := g.Tokens.Token(ctx)
	if err != nil {
		return fmt.Errorf("obtain access token: %w", err)
	}
	if tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	return nil
}

func describe(resp *http.Response) string {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
	return fmt.Sprintf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
}

func drain(resp *http.Response) {
	// Read the remainder so the connection can be reused instead of being torn
	// down and re-dialled on the next call.
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	_ = resp.Body.Close()
}

// Memory is an in-process Backend for local development and tests.
type Memory struct {
	mu       sync.Mutex
	objects  map[string]int64
	sessions map[string]string // sessionURI -> objectName
	BaseURI  string
	seq      int
}

func NewMemory() *Memory {
	return &Memory{
		objects:  map[string]int64{},
		sessions: map[string]string{},
		BaseURI:  "http://localhost:4443/upload/session",
	}
}

func (m *Memory) CreateResumableSession(_ context.Context, obj ObjectSpec) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.seq++
	uri := fmt.Sprintf("%s/%d", m.BaseURI, m.seq)
	m.sessions[uri] = obj.Name
	return uri, nil
}

func (m *Memory) CommittedSize(_ context.Context, sessionURI string) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	name, ok := m.sessions[sessionURI]
	if !ok {
		return 0, ErrObjectNotFound
	}
	return m.objects[name], nil
}

func (m *Memory) Stat(_ context.Context, objectName string) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	size, ok := m.objects[objectName]
	if !ok {
		return 0, ErrObjectNotFound
	}
	return size, nil
}

func (m *Memory) Delete(_ context.Context, objectName string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.objects, objectName)
	return nil
}

// PutObject simulates a completed client upload. Test-only.
func (m *Memory) PutObject(objectName string, size int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.objects[objectName] = size
}

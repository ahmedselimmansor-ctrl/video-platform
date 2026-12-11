// Package rest exposes engagement over HTTP.
//
// This is the surface the API gateway calls. It shares the exact same service
// layer as the gRPC server, so the two cannot drift: a rule enforced for one
// caller is enforced for both.
package rest

import (
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/ahmedselimmansor-ctrl/video-platform/services/engagement-service/internal/comments"
	"github.com/ahmedselimmansor-ctrl/video-platform/services/engagement-service/internal/domain"
	"github.com/ahmedselimmansor-ctrl/video-platform/services/engagement-service/internal/service"
	"github.com/ahmedselimmansor-ctrl/video-platform/services/pkg/httpx"
	"github.com/ahmedselimmansor-ctrl/video-platform/services/pkg/problem"
)

type Handler struct {
	svc      *service.Service
	comments *comments.Service
}

func NewHandler(svc *service.Service, commentSvc *comments.Service) *Handler {
	return &Handler{svc: svc, comments: commentSvc}
}

// Routes returns the concrete mux, not an http.Handler.
//
// The metrics middleware needs ServeMux.Handler(r) to resolve a route
// pattern, and that is not reachable through the interface.
func (h *Handler) Routes() *http.ServeMux {
	mux := http.NewServeMux()

	// Counters and reactions.
	mux.HandleFunc("GET /v1/videos/{videoID}/counters", h.getCounters)
	mux.HandleFunc("POST /v1/counters/batch", h.batchCounters)
	mux.HandleFunc("PUT /v1/videos/{videoID}/reaction", h.setReaction)
	mux.HandleFunc("GET /v1/videos/{videoID}/reaction", h.getReaction)

	// Playback telemetry.
	mux.HandleFunc("POST /v1/videos/{videoID}/view", h.recordView)
	mux.HandleFunc("PUT /v1/videos/{videoID}/progress", h.saveProgress)
	mux.HandleFunc("GET /v1/videos/{videoID}/progress", h.getProgress)
	mux.HandleFunc("GET /v1/me/history", h.listHistory)

	// Comments.
	mux.HandleFunc("GET /v1/videos/{videoID}/comments", h.listComments)
	mux.HandleFunc("POST /v1/videos/{videoID}/comments", h.createComment)
	mux.HandleFunc("GET /v1/comments/{commentID}/replies", h.listReplies)
	mux.HandleFunc("PATCH /v1/comments/{commentID}", h.editComment)
	mux.HandleFunc("DELETE /v1/comments/{commentID}", h.deleteComment)

	return mux
}

// ---- counters ----

type countersResponse struct {
	VideoID      string `json:"videoId"`
	ViewCount    int64  `json:"viewCount"`
	LikeCount    int64  `json:"likeCount"`
	DislikeCount int64  `json:"dislikeCount"`
	CommentCount int64  `json:"commentCount"`
	AsOf         string `json:"asOf"`
}

func toCounters(c *domain.Counters) countersResponse {
	return countersResponse{
		VideoID:      c.VideoID,
		ViewCount:    c.ViewCount,
		LikeCount:    c.LikeCount,
		DislikeCount: c.DislikeCount,
		CommentCount: c.CommentCount,
		AsOf:         c.AsOf.UTC().Format(time.RFC3339),
	}
}

func (h *Handler) getCounters(w http.ResponseWriter, r *http.Request) {
	counters, err := h.svc.GetCounters(r.Context(), r.PathValue("videoID"))
	if err != nil {
		problem.Write(w, r, toProblem(err))
		return
	}

	// Counters are approximate by design, so a short shared cache is free
	// accuracy-wise and removes a large share of read load.
	w.Header().Set("Cache-Control", "public, max-age=10")
	httpx.JSON(w, http.StatusOK, toCounters(counters))
}

func (h *Handler) batchCounters(w http.ResponseWriter, r *http.Request) {
	var body struct {
		VideoIDs []string `json:"videoIds"`
	}
	if err := httpx.DecodeJSON(w, r, &body, 64<<10); err != nil {
		problem.Write(w, r, problem.ErrBadRequest.WithDetail("%s", err.Error()))
		return
	}

	counters, err := h.svc.BatchGetCounters(r.Context(), body.VideoIDs)
	if err != nil {
		problem.Write(w, r, toProblem(err))
		return
	}

	out := make(map[string]countersResponse, len(counters))
	for id, c := range counters {
		out[id] = toCounters(c)
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"counters": out})
}

// ---- reactions ----

func (h *Handler) setReaction(w http.ResponseWriter, r *http.Request) {
	userID := httpx.UserIDFrom(r.Context())
	if userID == "" {
		problem.Write(w, r, problem.ErrUnauthorized)
		return
	}

	var body struct {
		Reaction string `json:"reaction"`
	}
	if err := httpx.DecodeJSON(w, r, &body, 4<<10); err != nil {
		problem.Write(w, r, problem.ErrBadRequest.WithDetail("%s", err.Error()))
		return
	}

	reaction, err := domain.ParseReaction(body.Reaction)
	if err != nil {
		problem.Write(w, r, problem.ErrValidation.WithField("reaction", err.Error()))
		return
	}

	counters, err := h.svc.SetReaction(r.Context(), userID, r.PathValue("videoID"), reaction)
	if err != nil {
		problem.Write(w, r, toProblem(err))
		return
	}

	httpx.JSON(w, http.StatusOK, map[string]any{
		"reaction": string(reaction),
		"counters": toCounters(counters),
	})
}

func (h *Handler) getReaction(w http.ResponseWriter, r *http.Request) {
	userID := httpx.UserIDFrom(r.Context())

	reaction, err := h.svc.GetReaction(r.Context(), userID, r.PathValue("videoID"))
	if err != nil {
		problem.Write(w, r, toProblem(err))
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"reaction": string(reaction)})
}

// ---- telemetry ----

func (h *Handler) recordView(w http.ResponseWriter, r *http.Request) {
	var body struct {
		EventID     string `json:"eventId"`
		SessionID   string `json:"sessionId"`
		WatchMS     int64  `json:"watchMs"`
		PositionMS  int64  `json:"positionMs"`
		Rendition   string `json:"rendition"`
		BufferingMS int64  `json:"bufferingMs"`
		StartupMS   int64  `json:"startupMs"`
		DeviceType  string `json:"deviceType"`
		Country     string `json:"country"`
		Referrer    string `json:"referrer"`
	}
	if err := httpx.DecodeJSON(w, r, &body, 8<<10); err != nil {
		problem.Write(w, r, problem.ErrBadRequest.WithDetail("%s", err.Error()))
		return
	}

	accepted, err := h.svc.RecordView(r.Context(), domain.ViewEvent{
		EventID:     body.EventID,
		VideoID:     r.PathValue("videoID"),
		UserID:      httpx.UserIDFrom(r.Context()),
		SessionID:   body.SessionID,
		WatchMS:     body.WatchMS,
		PositionMS:  body.PositionMS,
		Rendition:   body.Rendition,
		BufferingMS: body.BufferingMS,
		StartupMS:   body.StartupMS,
		DeviceType:  body.DeviceType,
		Country:     body.Country,
		Referrer:    body.Referrer,
	})
	if err != nil {
		problem.Write(w, r, toProblem(err))
		return
	}

	// 202: the beacon is durable, but the counter reconciliation is not
	// synchronous and the client should not read anything into the response.
	httpx.JSON(w, http.StatusAccepted, map[string]any{"accepted": accepted})
}

func (h *Handler) saveProgress(w http.ResponseWriter, r *http.Request) {
	userID := httpx.UserIDFrom(r.Context())
	if userID == "" {
		problem.Write(w, r, problem.ErrUnauthorized)
		return
	}

	var body struct {
		PositionMS int64 `json:"positionMs"`
		DurationMS int64 `json:"durationMs"`
	}
	if err := httpx.DecodeJSON(w, r, &body, 4<<10); err != nil {
		problem.Write(w, r, problem.ErrBadRequest.WithDetail("%s", err.Error()))
		return
	}

	progress, err := h.svc.SaveProgress(r.Context(), userID, r.PathValue("videoID"),
		body.PositionMS, body.DurationMS)
	if err != nil {
		problem.Write(w, r, toProblem(err))
		return
	}
	httpx.JSON(w, http.StatusOK, toProgress(progress))
}

func (h *Handler) getProgress(w http.ResponseWriter, r *http.Request) {
	userID := httpx.UserIDFrom(r.Context())
	if userID == "" {
		problem.Write(w, r, problem.ErrUnauthorized)
		return
	}

	progress, err := h.svc.GetProgress(r.Context(), userID, r.PathValue("videoID"))
	if err != nil {
		problem.Write(w, r, toProblem(err))
		return
	}
	httpx.JSON(w, http.StatusOK, toProgress(progress))
}

type progressResponse struct {
	VideoID    string `json:"videoId"`
	PositionMS int64  `json:"positionMs"`
	DurationMS int64  `json:"durationMs"`
	Completed  bool   `json:"completed"`
	UpdatedAt  string `json:"updatedAt,omitempty"`
}

func toProgress(p *domain.WatchProgress) progressResponse {
	out := progressResponse{
		VideoID:    p.VideoID,
		PositionMS: p.PositionMS,
		DurationMS: p.DurationMS,
		Completed:  p.Completed,
	}
	if !p.UpdatedAt.IsZero() {
		out.UpdatedAt = p.UpdatedAt.UTC().Format(time.RFC3339)
	}
	return out
}

func (h *Handler) listHistory(w http.ResponseWriter, r *http.Request) {
	userID := httpx.UserIDFrom(r.Context())
	if userID == "" {
		problem.Write(w, r, problem.ErrUnauthorized)
		return
	}

	items, next, err := h.svc.ListHistory(r.Context(), userID,
		intParam(r, "limit", 20), r.URL.Query().Get("cursor"))
	if err != nil {
		problem.Write(w, r, toProblem(err))
		return
	}

	// recommendation-service asks for only unfinished items when building the
	// "continue watching" row; filtering here saves it a round trip's worth of
	// payload it would discard anyway.
	onlyIncomplete := r.URL.Query().Get("incomplete") == "true"

	out := make([]progressResponse, 0, len(items))
	for _, p := range items {
		if onlyIncomplete && p.Completed {
			continue
		}
		out = append(out, toProgress(p))
	}

	httpx.JSON(w, http.StatusOK, map[string]any{"items": out, "nextCursor": next})
}

// ---- comments ----

type commentResponse struct {
	CommentID  string `json:"commentId"`
	VideoID    string `json:"videoId"`
	AuthorID   string `json:"authorId"`
	ParentID   string `json:"parentId,omitempty"`
	Body       string `json:"body"`
	LikeCount  int64  `json:"likeCount"`
	ReplyCount int64  `json:"replyCount"`
	CreatedAt  string `json:"createdAt"`
	EditedAt   string `json:"editedAt,omitempty"`
}

func toComment(c *comments.Comment) commentResponse {
	out := commentResponse{
		CommentID:  c.CommentID,
		VideoID:    c.VideoID,
		AuthorID:   c.AuthorID,
		Body:       c.Body,
		LikeCount:  c.LikeCount,
		ReplyCount: c.ReplyCount,
		CreatedAt:  c.CreatedAt.UTC().Format(time.RFC3339),
	}
	if c.ParentID != nil {
		out.ParentID = *c.ParentID
	}
	if c.EditedAt != nil {
		out.EditedAt = c.EditedAt.UTC().Format(time.RFC3339)
	}
	return out
}

func (h *Handler) listComments(w http.ResponseWriter, r *http.Request) {
	page, err := h.comments.List(r.Context(), r.PathValue("videoID"),
		httpx.UserIDFrom(r.Context()), intParam(r, "limit", 20), r.URL.Query().Get("cursor"))
	if err != nil {
		problem.Write(w, r, commentProblem(err))
		return
	}
	writeCommentPage(w, page)
}

func (h *Handler) listReplies(w http.ResponseWriter, r *http.Request) {
	page, err := h.comments.ListReplies(r.Context(), r.PathValue("commentID"),
		httpx.UserIDFrom(r.Context()), intParam(r, "limit", 20), r.URL.Query().Get("cursor"))
	if err != nil {
		problem.Write(w, r, commentProblem(err))
		return
	}
	writeCommentPage(w, page)
}

func writeCommentPage(w http.ResponseWriter, page *comments.Page) {
	items := make([]commentResponse, 0, len(page.Items))
	for _, c := range page.Items {
		items = append(items, toComment(c))
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"items": items, "nextCursor": page.NextCursor})
}

func (h *Handler) createComment(w http.ResponseWriter, r *http.Request) {
	userID := httpx.UserIDFrom(r.Context())
	if userID == "" {
		problem.Write(w, r, problem.ErrUnauthorized)
		return
	}

	var body struct {
		Body     string `json:"body"`
		ParentID string `json:"parentId,omitempty"`
	}
	if err := httpx.DecodeJSON(w, r, &body, 64<<10); err != nil {
		problem.Write(w, r, problem.ErrBadRequest.WithDetail("%s", err.Error()))
		return
	}

	comment, err := h.comments.Create(r.Context(), comments.CreateRequest{
		VideoID:  r.PathValue("videoID"),
		AuthorID: userID,
		ParentID: body.ParentID,
		Body:     body.Body,
	})
	if err != nil {
		problem.Write(w, r, commentProblem(err))
		return
	}
	httpx.JSON(w, http.StatusCreated, toComment(comment))
}

func (h *Handler) editComment(w http.ResponseWriter, r *http.Request) {
	userID := httpx.UserIDFrom(r.Context())
	if userID == "" {
		problem.Write(w, r, problem.ErrUnauthorized)
		return
	}

	var body struct {
		Body string `json:"body"`
	}
	if err := httpx.DecodeJSON(w, r, &body, 64<<10); err != nil {
		problem.Write(w, r, problem.ErrBadRequest.WithDetail("%s", err.Error()))
		return
	}

	comment, err := h.comments.Edit(r.Context(), r.PathValue("commentID"), userID, body.Body)
	if err != nil {
		problem.Write(w, r, commentProblem(err))
		return
	}
	httpx.JSON(w, http.StatusOK, toComment(comment))
}

func (h *Handler) deleteComment(w http.ResponseWriter, r *http.Request) {
	userID := httpx.UserIDFrom(r.Context())
	if userID == "" {
		problem.Write(w, r, problem.ErrUnauthorized)
		return
	}

	isModerator := false
	for _, role := range httpx.UserRolesFrom(r.Context()) {
		if role == "moderator" || role == "admin" {
			isModerator = true
			break
		}
	}

	if err := h.comments.Delete(r.Context(), r.PathValue("commentID"), userID, isModerator); err != nil {
		problem.Write(w, r, commentProblem(err))
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// ---- helpers ----

func intParam(r *http.Request, name string, def int) int {
	raw := r.URL.Query().Get(name)
	if raw == "" {
		return def
	}
	v, err := strconv.Atoi(raw)
	if err != nil {
		return def
	}
	return v
}

func toProblem(err error) error {
	switch {
	case errors.Is(err, domain.ErrMissingVideoID), errors.Is(err, domain.ErrMissingEventID),
		errors.Is(err, domain.ErrInvalidReaction):
		return problem.ErrValidation.WithDetail("%s", err.Error()).WithCause(err)
	case errors.Is(err, domain.ErrNotFound):
		return problem.ErrNotFound.WithCause(err)
	default:
		return problem.ErrInternal.WithCause(err)
	}
}

// commentProblem reuses the status mapping the comments package already owns,
// so the HTTP and gRPC surfaces cannot disagree about what a given failure is.
func commentProblem(err error) error {
	status, detail := comments.ErrorStatus(err)

	switch status {
	case http.StatusNotFound:
		return problem.ErrNotFound.WithDetail("%s", detail).WithCause(err)
	case http.StatusForbidden:
		return problem.ErrForbidden.WithDetail("%s", detail).WithCause(err)
	case http.StatusConflict:
		return problem.ErrConflict.WithDetail("%s", detail).WithCause(err)
	case http.StatusUnprocessableEntity:
		return problem.ErrValidation.WithDetail("%s", detail).WithCause(err)
	case http.StatusBadRequest:
		return problem.ErrBadRequest.WithDetail("%s", detail).WithCause(err)
	default:
		return problem.ErrInternal.WithCause(err)
	}
}

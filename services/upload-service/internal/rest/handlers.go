// Package rest exposes the upload API over HTTP.
//
// The gateway calls upload-service over gRPC in production; this surface exists
// so the service is directly usable in local development and by tooling, and it
// shares the exact same service layer, so behaviour cannot drift between them.
package rest

import (
	"errors"
	"net/http"
	"strings"

	"github.com/ahmedselimmansor-ctrl/video-platform/services/pkg/httpx"
	"github.com/ahmedselimmansor-ctrl/video-platform/services/pkg/problem"
	"github.com/ahmedselimmansor-ctrl/video-platform/services/upload-service/internal/domain"
	"github.com/ahmedselimmansor-ctrl/video-platform/services/upload-service/internal/service"
)

type Handler struct {
	svc *service.Service
}

func NewHandler(svc *service.Service) *Handler { return &Handler{svc: svc} }

// Routes returns the concrete mux, not an http.Handler.
//
// The metrics middleware needs ServeMux.Handler(r) to resolve a route
// pattern, and that is not reachable through the interface.
func (h *Handler) Routes() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/uploads", h.create)
	mux.HandleFunc("GET /v1/uploads/{sessionID}", h.get)
	mux.HandleFunc("POST /v1/uploads/{sessionID}/complete", h.complete)
	mux.HandleFunc("DELETE /v1/uploads/{sessionID}", h.abort)
	return mux
}

type createRequest struct {
	Filename    string `json:"filename"`
	ContentType string `json:"content_type"`
	SizeBytes   int64  `json:"size_bytes"`
	Title       string `json:"title,omitempty"`
	Description string `json:"description,omitempty"`
	Visibility  string `json:"visibility,omitempty"`
}

type sessionResponse struct {
	SessionID    string `json:"session_id"`
	VideoID      string `json:"video_id"`
	UploadURL    string `json:"upload_url"`
	ObjectName   string `json:"object_name"`
	ContentType  string `json:"content_type"`
	DeclaredSize int64  `json:"declared_size"`
	ReceivedSize int64  `json:"received_size"`
	Status       string `json:"status"`
	ChunkSize    int64  `json:"chunk_size"`
	ExpiresAt    string `json:"expires_at"`
	CreatedAt    string `json:"created_at"`
	CompletedAt  string `json:"completed_at,omitempty"`
}

func (h *Handler) create(w http.ResponseWriter, r *http.Request) {
	userID := httpx.UserIDFrom(r.Context())
	if userID == "" {
		problem.Write(w, r, problem.ErrUnauthorized)
		return
	}

	key := r.Header.Get("Idempotency-Key")
	if key == "" {
		problem.Write(w, r, problem.ErrBadRequest.
			WithDetail("the Idempotency-Key header is required so a retry cannot start a second upload"))
		return
	}

	var body createRequest
	if err := httpx.DecodeJSON(w, r, &body, 64<<10); err != nil {
		problem.Write(w, r, problem.ErrBadRequest.WithDetail("%s", err.Error()))
		return
	}

	session, err := h.svc.Create(r.Context(), service.CreateRequest{
		UserID:         userID,
		UserRole:       primaryRole(httpx.UserRolesFrom(r.Context())),
		Filename:       body.Filename,
		ContentType:    strings.TrimSpace(body.ContentType),
		SizeBytes:      body.SizeBytes,
		IdempotencyKey: key,
	})
	if err != nil {
		problem.Write(w, r, toProblem(err))
		return
	}
	httpx.JSON(w, http.StatusCreated, toResponse(session))
}

func (h *Handler) get(w http.ResponseWriter, r *http.Request) {
	userID := httpx.UserIDFrom(r.Context())
	if userID == "" {
		problem.Write(w, r, problem.ErrUnauthorized)
		return
	}
	session, err := h.svc.Get(r.Context(), r.PathValue("sessionID"), userID)
	if err != nil {
		problem.Write(w, r, toProblem(err))
		return
	}
	httpx.JSON(w, http.StatusOK, toResponse(session))
}

func (h *Handler) complete(w http.ResponseWriter, r *http.Request) {
	userID := httpx.UserIDFrom(r.Context())
	if userID == "" {
		problem.Write(w, r, problem.ErrUnauthorized)
		return
	}
	session, err := h.svc.Complete(r.Context(), r.PathValue("sessionID"), userID)
	if err != nil {
		problem.Write(w, r, toProblem(err))
		return
	}
	httpx.JSON(w, http.StatusOK, toResponse(session))
}

func (h *Handler) abort(w http.ResponseWriter, r *http.Request) {
	userID := httpx.UserIDFrom(r.Context())
	if userID == "" {
		problem.Write(w, r, problem.ErrUnauthorized)
		return
	}
	if err := h.svc.Abort(r.Context(), r.PathValue("sessionID"), userID); err != nil {
		problem.Write(w, r, toProblem(err))
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func toResponse(s *domain.Session) sessionResponse {
	out := sessionResponse{
		SessionID:    s.SessionID,
		VideoID:      s.VideoID,
		UploadURL:    s.UploadURL,
		ObjectName:   s.ObjectName,
		ContentType:  s.ContentType,
		DeclaredSize: s.DeclaredSize,
		ReceivedSize: s.ReceivedSize,
		Status:       string(s.Status),
		ChunkSize:    domain.ChunkSize,
		ExpiresAt:    s.ExpiresAt.UTC().Format("2006-01-02T15:04:05Z"),
		CreatedAt:    s.CreatedAt.UTC().Format("2006-01-02T15:04:05Z"),
	}
	if s.CompletedAt != nil {
		out.CompletedAt = s.CompletedAt.UTC().Format("2006-01-02T15:04:05Z")
	}
	return out
}

func primaryRole(roles []string) string {
	rank := map[string]int{"viewer": 0, "creator": 1, "moderator": 2, "admin": 3}
	best, bestRank := "viewer", 0
	for _, r := range roles {
		if v, ok := rank[strings.TrimSpace(r)]; ok && v > bestRank {
			best, bestRank = strings.TrimSpace(r), v
		}
	}
	return best
}

func toProblem(err error) error {
	switch {
	case errors.Is(err, domain.ErrSessionNotFound):
		return problem.ErrNotFound.WithDetail("upload session not found").WithCause(err)
	case errors.Is(err, domain.ErrUnsupportedContentType):
		return problem.ErrUnsupportedType.WithDetail("%s", err.Error()).WithCause(err)
	case errors.Is(err, domain.ErrSizeTooLarge):
		return problem.ErrPayloadTooLarge.WithDetail("%s", err.Error()).WithCause(err)
	case errors.Is(err, domain.ErrSizeTooSmall):
		return problem.ErrValidation.WithField("size_bytes", err.Error()).WithCause(err)
	case errors.Is(err, domain.ErrQuotaExceeded):
		return problem.ErrQuotaExceeded.WithDetail("%s", err.Error()).WithRetryAfter(3600).WithCause(err)
	case errors.Is(err, domain.ErrSessionExpired):
		return problem.ErrConflict.WithDetail("upload session expired; start a new one").WithCause(err)
	case errors.Is(err, domain.ErrSessionTerminal):
		return problem.ErrConflict.WithDetail("%s", err.Error()).WithCause(err)
	default:
		return problem.ErrInternal.WithCause(err)
	}
}

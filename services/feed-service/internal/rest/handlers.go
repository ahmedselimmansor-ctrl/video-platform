// Package rest exposes feed-service over HTTP.
//
// This is the surface the API gateway and recommendation-service call. It
// shares the service layer with the gRPC server, so a rule enforced for one
// caller is enforced for both.
package rest

import (
	"net/http"
	"strconv"
	"time"

	"github.com/ahmedselimmansor-ctrl/video-platform/services/feed-service/internal/fanout"
	"github.com/ahmedselimmansor-ctrl/video-platform/services/feed-service/internal/service"
	"github.com/ahmedselimmansor-ctrl/video-platform/services/pkg/httpx"
	"github.com/ahmedselimmansor-ctrl/video-platform/services/pkg/problem"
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

	mux.HandleFunc("GET /v1/feed/home", h.homeFeed)
	mux.HandleFunc("GET /v1/feed/subscriptions", h.subscriptionFeed)
	mux.HandleFunc("GET /v1/trending", h.trending)

	mux.HandleFunc("POST /v1/channels/{channelID}/subscribe", h.subscribe)
	mux.HandleFunc("DELETE /v1/channels/{channelID}/subscribe", h.unsubscribe)
	mux.HandleFunc("GET /v1/channels/{channelID}/subscribers/count", h.subscriberCount)

	// Called by recommendation-service when building the candidate pool.
	mux.HandleFunc("GET /v1/users/{userID}/context", h.viewerContext)

	// Called by transcode-service's publish path (via the gateway or directly)
	// when a video becomes ready.
	mux.HandleFunc("POST /v1/fanout", h.fanOut)

	return mux
}

type feedItemResponse struct {
	VideoID      string  `json:"videoId"`
	OwnerID      string  `json:"ownerId"`
	Title        string  `json:"title"`
	ThumbnailURL string  `json:"thumbnailUrl,omitempty"`
	DurationMS   int64   `json:"durationMs"`
	ViewCount    int64   `json:"viewCount"`
	PublishedAt  string  `json:"publishedAt,omitempty"`
	Reason       string  `json:"reason,omitempty"`
	Score        float64 `json:"score,omitempty"`
}

func toItems(items []fanout.Item) []feedItemResponse {
	out := make([]feedItemResponse, 0, len(items))
	for _, it := range items {
		row := feedItemResponse{
			VideoID:      it.VideoID,
			OwnerID:      it.OwnerID,
			Title:        it.Title,
			ThumbnailURL: it.ThumbnailURL,
			DurationMS:   it.DurationMS,
			ViewCount:    it.ViewCount,
			Reason:       it.Reason,
			Score:        it.Score,
		}
		if !it.PublishedAt.IsZero() {
			row.PublishedAt = it.PublishedAt.UTC().Format(time.RFC3339)
		}
		out = append(out, row)
	}
	return out
}

func (h *Handler) homeFeed(w http.ResponseWriter, r *http.Request) {
	userID := httpx.UserIDFrom(r.Context())
	if userID == "" {
		// Anonymous callers get trending, which is the honest answer when
		// there is no history to personalise against.
		h.trending(w, r)
		return
	}

	items, next, err := h.svc.HomeFeed(r.Context(), userID,
		intParam(r, "limit", 20), r.URL.Query().Get("cursor"))
	if err != nil {
		problem.Write(w, r, problem.ErrInternal.WithCause(err))
		return
	}

	// A personalised feed is per-user, so it must never land in a shared cache.
	w.Header().Set("Cache-Control", "private, max-age=30")
	httpx.JSON(w, http.StatusOK, map[string]any{
		"items":      toItems(items),
		"nextCursor": nullable(next),
	})
}

func (h *Handler) subscriptionFeed(w http.ResponseWriter, r *http.Request) {
	userID := httpx.UserIDFrom(r.Context())
	if userID == "" {
		problem.Write(w, r, problem.ErrUnauthorized)
		return
	}

	items, next, err := h.svc.SubscriptionFeed(r.Context(), userID,
		intParam(r, "limit", 20), r.URL.Query().Get("cursor"))
	if err != nil {
		problem.Write(w, r, problem.ErrInternal.WithCause(err))
		return
	}

	w.Header().Set("Cache-Control", "private, max-age=30")
	httpx.JSON(w, http.StatusOK, map[string]any{
		"items":      toItems(items),
		"nextCursor": nullable(next),
	})
}

func (h *Handler) trending(w http.ResponseWriter, r *http.Request) {
	country := r.URL.Query().Get("country")
	if country == "" {
		country = "US"
	}

	items, next, err := h.svc.Trending(r.Context(), country,
		intParam(r, "limit", 20), r.URL.Query().Get("cursor"))
	if err != nil {
		problem.Write(w, r, problem.ErrInternal.WithCause(err))
		return
	}

	// Trending is identical for everyone in a country, so it is the one feed
	// that is worth caching at the edge.
	w.Header().Set("Cache-Control", "public, max-age=300")
	httpx.JSON(w, http.StatusOK, map[string]any{
		"items":      toItems(items),
		"nextCursor": nullable(next),
	})
}

func (h *Handler) subscribe(w http.ResponseWriter, r *http.Request) {
	userID := httpx.UserIDFrom(r.Context())
	if userID == "" {
		problem.Write(w, r, problem.ErrUnauthorized)
		return
	}

	notify := r.URL.Query().Get("notify")
	if notify == "" {
		notify = "all"
	}

	count, err := h.svc.Subscribe(r.Context(), userID, r.PathValue("channelID"), notify)
	if err != nil {
		problem.Write(w, r, problem.ErrValidation.WithDetail("%s", err.Error()).WithCause(err))
		return
	}

	httpx.JSON(w, http.StatusOK, map[string]any{
		"subscribed":      true,
		"subscriberCount": count,
	})
}

func (h *Handler) unsubscribe(w http.ResponseWriter, r *http.Request) {
	userID := httpx.UserIDFrom(r.Context())
	if userID == "" {
		problem.Write(w, r, problem.ErrUnauthorized)
		return
	}

	count, err := h.svc.Unsubscribe(r.Context(), userID, r.PathValue("channelID"))
	if err != nil {
		problem.Write(w, r, problem.ErrInternal.WithCause(err))
		return
	}

	httpx.JSON(w, http.StatusOK, map[string]any{
		"subscribed":      false,
		"subscriberCount": count,
	})
}

func (h *Handler) subscriberCount(w http.ResponseWriter, r *http.Request) {
	count, err := h.svc.SubscriberCount(r.Context(), r.PathValue("channelID"))
	if err != nil {
		problem.Write(w, r, problem.ErrInternal.WithCause(err))
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"subscriberCount": count})
}

// viewerContext gives recommendation-service what it needs to build a
// candidate pool.
//
// It returns only what feed-service actually owns — the subscription graph and
// the categories derived from it. Watch history belongs to engagement-service
// and the recommender fetches it there concurrently, rather than making this
// endpoint a fan-in that fails whenever either dependency does.
func (h *Handler) viewerContext(w http.ResponseWriter, r *http.Request) {
	userID := r.PathValue("userID")
	if caller := httpx.UserIDFrom(r.Context()); caller != "" && caller != userID {
		// One user's context must not be readable by another.
		problem.Write(w, r, problem.ErrForbidden)
		return
	}

	channels, categories, err := h.svc.ViewerContext(r.Context(), userID)
	if err != nil {
		problem.Write(w, r, problem.ErrInternal.WithCause(err))
		return
	}

	httpx.JSON(w, http.StatusOK, map[string]any{
		"subscribedChannels":  channels,
		"preferredCategories": categories,
	})
}

func (h *Handler) fanOut(w http.ResponseWriter, r *http.Request) {
	var body struct {
		VideoID      string `json:"videoId"`
		OwnerID      string `json:"ownerId"`
		Title        string `json:"title"`
		ThumbnailURL string `json:"thumbnailUrl"`
		DurationMS   int64  `json:"durationMs"`
		PublishedAt  string `json:"publishedAt"`
	}
	if err := httpx.DecodeJSON(w, r, &body, 16<<10); err != nil {
		problem.Write(w, r, problem.ErrBadRequest.WithDetail("%s", err.Error()))
		return
	}
	if body.VideoID == "" || body.OwnerID == "" {
		problem.Write(w, r, problem.ErrValidation.
			WithField("videoId", "videoId and ownerId are required"))
		return
	}

	item := fanout.Item{
		VideoID:      body.VideoID,
		OwnerID:      body.OwnerID,
		Title:        body.Title,
		ThumbnailURL: body.ThumbnailURL,
		DurationMS:   body.DurationMS,
		Reason:       "subscription",
		PublishedAt:  time.Now().UTC(),
	}
	if body.PublishedAt != "" {
		if at, err := time.Parse(time.RFC3339, body.PublishedAt); err == nil {
			item.PublishedAt = at
		}
	}

	result, err := h.svc.FanOut(r.Context(), body.OwnerID, item)
	if err != nil {
		// Report progress even on failure: a partial fan-out means some
		// subscribers have the item and the caller needs to know to retry.
		httpx.JSON(w, http.StatusServiceUnavailable, map[string]any{
			"subscribersWritten": result.SubscribersWritten,
			"usedReadFanout":     result.UsedReadFanout,
			"error":              err.Error(),
		})
		return
	}

	httpx.JSON(w, http.StatusOK, map[string]any{
		"subscribersWritten": result.SubscribersWritten,
		"usedReadFanout":     result.UsedReadFanout,
	})
}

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

// nullable renders an absent cursor as JSON null rather than "", so a client
// can test for it without knowing our sentinel.
func nullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}

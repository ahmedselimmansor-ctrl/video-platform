package httpx

import (
	"context"
	"log/slog"
	"net/http"
	"runtime/debug"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/ahmedselimmansor-ctrl/video-platform/services/pkg/log"
	"github.com/ahmedselimmansor-ctrl/video-platform/services/pkg/metrics"
	"github.com/ahmedselimmansor-ctrl/video-platform/services/pkg/problem"
)

type contextKey string

const (
	ctxRequestID contextKey = "request_id"
	ctxUserID    contextKey = "user_id"
	ctxUserRoles contextKey = "user_roles"
	ctxTraceID   contextKey = "trace_id"
)

// Middleware is the standard decorator shape.
type Middleware func(http.Handler) http.Handler

// Chain applies middleware so that the first argument is the outermost layer.
func Chain(h http.Handler, mw ...Middleware) http.Handler {
	for i := len(mw) - 1; i >= 0; i-- {
		h = mw[i](h)
	}
	return h
}

// RequestID assigns or propagates a correlation ID and echoes it back so a user
// reporting a problem can quote an ID that appears in our logs.
func RequestID(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := r.Header.Get("X-Request-Id")
		if id == "" {
			id = uuid.NewString()
		}
		ctx := context.WithValue(r.Context(), ctxRequestID, id)

		// W3C traceparent: version-traceid-spanid-flags
		if tp := r.Header.Get("traceparent"); tp != "" {
			if parts := strings.Split(tp, "-"); len(parts) >= 3 && len(parts[1]) == 32 {
				ctx = context.WithValue(ctx, ctxTraceID, parts[1])
			}
		}

		w.Header().Set("X-Request-Id", id)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// TrustedIdentity reads the identity headers the gateway sets after validating
// a token.
//
// These headers are stripped from inbound external traffic at the gateway. This
// middleware runs only on the internal mesh, where mTLS establishes that the
// caller is a mesh peer. Never mount it on an internet-facing listener — doing
// so would let any client claim any user ID.
func TrustedIdentity(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		if uid := r.Header.Get("X-User-Id"); uid != "" {
			ctx = context.WithValue(ctx, ctxUserID, uid)
		}
		if roles := r.Header.Get("X-User-Roles"); roles != "" {
			ctx = context.WithValue(ctx, ctxUserRoles, strings.Split(roles, ","))
		}
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// Logger emits one structured line per request and attaches a request-scoped
// logger to the context.
func Logger(base *slog.Logger) Middleware {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			start := time.Now()

			l := base.With(
				slog.String("request_id", RequestIDFrom(r.Context())),
				slog.String("method", r.Method),
				slog.String("path", r.URL.Path),
			)
			if tid := TraceIDFrom(r.Context()); tid != "" {
				l = l.With(slog.String("trace_id", tid))
			}
			if uid := UserIDFrom(r.Context()); uid != "" {
				l = l.With(slog.String("user_id", uid))
			}

			rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
			next.ServeHTTP(rec, r.WithContext(log.WithContext(r.Context(), l)))

			// Health probes at info level drown out everything else.
			if r.URL.Path == "/healthz" || r.URL.Path == "/readyz" {
				return
			}

			attrs := []any{
				slog.Int("status", rec.status),
				slog.Int64("bytes", rec.written),
				slog.Duration("duration", time.Since(start)),
			}
			switch {
			case rec.status >= 500:
				l.Error("request failed", attrs...)
			case rec.status >= 400:
				l.Warn("request rejected", attrs...)
			default:
				l.Info("request", attrs...)
			}
		})
	}
}

// Recover turns a panic into a 500 instead of killing the process and every
// other in-flight request it was serving.
func Recover(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if rec := recover(); rec != nil {
				log.FromContext(r.Context()).Error("panic recovered",
					slog.Any("panic", rec),
					slog.String("stack", string(debug.Stack())),
				)
				problem.Write(w, r, problem.ErrInternal)
			}
		}()
		next.ServeHTTP(w, r)
	})
}

// Timeout bounds handler execution. Without it a slow downstream call pins a
// goroutine and a connection for as long as the client is willing to wait.
func Timeout(d time.Duration) Middleware {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ctx, cancel := context.WithTimeout(r.Context(), d)
			defer cancel()
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}

// SecurityHeaders sets the defaults for any JSON API surface.
func SecurityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "strict-origin-when-cross-origin")
		h.Set("Cross-Origin-Resource-Policy", "same-site")
		next.ServeHTTP(w, r)
	})
}

// Context accessors.

func RequestIDFrom(ctx context.Context) string {
	v, _ := ctx.Value(ctxRequestID).(string)
	return v
}

func TraceIDFrom(ctx context.Context) string {
	v, _ := ctx.Value(ctxTraceID).(string)
	return v
}

func UserIDFrom(ctx context.Context) string {
	v, _ := ctx.Value(ctxUserID).(string)
	return v
}

func UserRolesFrom(ctx context.Context) []string {
	v, _ := ctx.Value(ctxUserRoles).([]string)
	return v
}

// WithUserID is used by tests and by the gRPC bridge.
func WithUserID(ctx context.Context, userID string) context.Context {
	return context.WithValue(ctx, ctxUserID, userID)
}

type statusRecorder struct {
	http.ResponseWriter
	status      int
	written     int64
	wroteHeader bool
}

func (r *statusRecorder) WriteHeader(code int) {
	if r.wroteHeader {
		return
	}
	r.status = code
	r.wroteHeader = true
	r.ResponseWriter.WriteHeader(code)
}

func (r *statusRecorder) Write(b []byte) (int, error) {
	if !r.wroteHeader {
		r.WriteHeader(http.StatusOK)
	}
	n, err := r.ResponseWriter.Write(b)
	r.written += int64(n)
	return n, err
}

// Unwrap lets http.ResponseController reach the underlying writer for
// flushing and hijacking (used by the SSE and WebSocket paths).
func (r *statusRecorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }

// Metrics records request count, latency and in-flight depth.
//
// It takes the mux rather than only the handler chain. Middleware runs *before*
// routing, so r.Pattern is not populated yet — reading it there labels every
// request with the outer catch-all and collapses the whole service onto one
// series, which is safe but tells you nothing. ServeMux.Handler(r) performs the
// match without executing it, which is what makes a real route label possible.
//
// The label is deliberately the pattern, never the concrete path: recording
// "/v1/videos/9a2b-…" would mint a fresh time series per video and take
// Prometheus down with it.
func Metrics(registry *metrics.Registry, mux *http.ServeMux) Middleware {
	return func(next http.Handler) http.Handler {
		if registry == nil {
			return next
		}
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// Probes and the scrape itself fire every few seconds and would
			// dominate the request rate the autoscaler reads.
			switch r.URL.Path {
			case "/healthz", "/readyz", "/metrics":
				next.ServeHTTP(w, r)
				return
			}

			route := "unmatched"
			if mux != nil {
				if _, pattern := mux.Handler(r); pattern != "" {
					// Strip the leading method, e.g. "GET /v1/videos/{videoID}".
					if _, path, found := strings.Cut(pattern, " "); found {
						route = path
					} else {
						route = pattern
					}
				}
			}

			start := time.Now()
			registry.IncInFlight()
			defer registry.DecInFlight()

			rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
			next.ServeHTTP(rec, r)

			registry.ObserveRequest(r.Method, route, rec.status, time.Since(start))
		})
	}
}

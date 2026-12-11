// Package httpx provides the HTTP server every Go service runs: health
// endpoints, metrics, the standard middleware chain, and graceful shutdown.
package httpx

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/ahmedselimmansor-ctrl/video-platform/services/pkg/metrics"
)

// Server wraps http.Server with the health-state machine Kubernetes probes read.
type Server struct {
	http   *http.Server
	log    *slog.Logger
	ready  atomic.Bool
	live   atomic.Bool
	checks []ReadinessCheck
}

// ReadinessCheck reports whether a dependency is usable. Checks run on every
// /readyz call with a short timeout — a readiness probe that blocks is worse
// than one that fails.
type ReadinessCheck struct {
	Name  string
	Check func(context.Context) error
}

type Options struct {
	Port            int
	Handler         http.Handler
	Logger          *slog.Logger
	ReadinessChecks []ReadinessCheck
	// Metrics, when set, is exposed at /metrics for Prometheus to scrape.
	// The HPAs scale on what this publishes, so a service without it silently
	// falls back to the CPU guardrail.
	Metrics *metrics.Registry

	ReadHeaderTimeout time.Duration
	ReadTimeout       time.Duration
	WriteTimeout      time.Duration
	IdleTimeout       time.Duration
}

func NewServer(opts Options) *Server {
	if opts.ReadHeaderTimeout == 0 {
		// Bounds Slowloris: a client that opens a connection and dribbles
		// headers holds a goroutine until this fires.
		opts.ReadHeaderTimeout = 5 * time.Second
	}
	if opts.ReadTimeout == 0 {
		opts.ReadTimeout = 30 * time.Second
	}
	if opts.WriteTimeout == 0 {
		opts.WriteTimeout = 30 * time.Second
	}
	if opts.IdleTimeout == 0 {
		opts.IdleTimeout = 120 * time.Second
	}
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}

	s := &Server{
		log:    opts.Logger,
		checks: opts.ReadinessChecks,
	}
	s.live.Store(true)

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", s.handleLive)
	mux.HandleFunc("GET /readyz", s.handleReady)
	if opts.Metrics != nil {
		mux.Handle("GET /metrics", opts.Metrics.Handler())
	}
	if opts.Handler != nil {
		mux.Handle("/", opts.Handler)
	}

	s.http = &http.Server{
		Addr:              fmt.Sprintf(":%d", opts.Port),
		Handler:           mux,
		ReadHeaderTimeout: opts.ReadHeaderTimeout,
		ReadTimeout:       opts.ReadTimeout,
		WriteTimeout:      opts.WriteTimeout,
		IdleTimeout:       opts.IdleTimeout,
	}
	return s
}

// SetReady flips the readiness state. Services call SetReady(true) once their
// dependencies are connected, and the shutdown path flips it to false first so
// the load balancer drains the pod before the server stops accepting.
func (s *Server) SetReady(ready bool) { s.ready.Store(ready) }

func (s *Server) Start() error {
	ln, err := net.Listen("tcp", s.http.Addr)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", s.http.Addr, err)
	}
	s.log.Info("http server listening", slog.String("addr", s.http.Addr))
	if err := s.http.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// Shutdown drains in-flight requests. It marks the server unready first and
// waits drainDelay so in-flight load balancer traffic stops arriving before the
// listener closes — without that pause, requests already in flight from the LB
// hit a closed socket and surface as 502s during every deploy.
func (s *Server) Shutdown(ctx context.Context, drainDelay time.Duration) error {
	s.ready.Store(false)
	s.log.Info("marked unready, draining", slog.Duration("delay", drainDelay))

	select {
	case <-time.After(drainDelay):
	case <-ctx.Done():
	}

	s.log.Info("shutting down http server")
	err := s.http.Shutdown(ctx)
	s.live.Store(false)
	return err
}

func (s *Server) handleLive(w http.ResponseWriter, _ *http.Request) {
	// Liveness answers "is this process wedged", not "are my dependencies up".
	// Conflating them means a database blip restarts every pod at once.
	if !s.live.Load() {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) handleReady(w http.ResponseWriter, r *http.Request) {
	if !s.ready.Load() {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "not_ready"})
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()

	results := make(map[string]string, len(s.checks))
	healthy := true
	for _, c := range s.checks {
		if err := c.Check(ctx); err != nil {
			results[c.Name] = "error: " + err.Error()
			healthy = false
			continue
		}
		results[c.Name] = "ok"
	}

	code := http.StatusOK
	statusText := "ready"
	if !healthy {
		code = http.StatusServiceUnavailable
		statusText = "degraded"
	}
	writeJSON(w, code, map[string]any{"status": statusText, "checks": results})
}

func writeJSON(w http.ResponseWriter, code int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(body)
}

// JSON writes a successful JSON response.
func JSON(w http.ResponseWriter, code int, body any) { writeJSON(w, code, body) }

// DecodeJSON reads and validates a JSON request body with a size limit, so a
// hostile client cannot exhaust memory with one request.
func DecodeJSON(w http.ResponseWriter, r *http.Request, dst any, maxBytes int64) error {
	if maxBytes <= 0 {
		maxBytes = 1 << 20 // 1 MiB
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxBytes)

	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	// A second value in the body usually means a client bug worth surfacing.
	if err := dec.Decode(&struct{}{}); err == nil {
		return errors.New("request body must contain a single JSON object")
	}
	return nil
}

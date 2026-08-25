// Package metrics exposes the Prometheus surface every Go service publishes.
//
// The HPAs in infra/k8s scale on request rate rather than CPU — see
// docs/01-system-design.md#scaling — and this is the mechanism that makes that
// possible. Without it the autoscaler has nothing to read and silently falls
// back to its CPU guardrail, which is the exact lagging signal the design
// argues against.
package metrics

import (
	"net/http"
	"strconv"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// Registry is this process's collector registry.
//
// A private registry rather than the default global one: the default is
// package-level mutable state that any dependency can write to, and a library
// registering a colliding metric would panic the process at init.
type Registry struct {
	reg *prometheus.Registry

	requests *prometheus.CounterVec
	duration *prometheus.HistogramVec
	inFlight prometheus.Gauge
	upstream *prometheus.CounterVec
	breaker  *prometheus.GaugeVec
}

// New builds the registry for a service. serviceName is attached as a constant
// label so a single Prometheus query can slice across the fleet.
func New(serviceName string) *Registry {
	reg := prometheus.NewRegistry()
	labels := prometheus.Labels{"service": serviceName}

	r := &Registry{
		reg: reg,

		// A counter, not a gauge of "requests per second". Exporting a
		// pre-computed rate throws away the ability to re-window it later and
		// breaks on restart; Prometheus computes rates from counters.
		requests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name:        "http_requests_total",
			Help:        "Total HTTP requests, by method, route and status class.",
			ConstLabels: labels,
		}, []string{"method", "route", "status"}),

		duration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:        "http_request_duration_seconds",
			Help:        "HTTP request latency.",
			ConstLabels: labels,
			// Buckets chosen around the documented budgets: the p99 target for
			// the watch path is 200ms, so the interesting resolution is below
			// that. The default buckets top out too coarse to see it.
			Buckets: []float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.2, 0.5, 1, 2.5, 5},
		}, []string{"method", "route"}),

		inFlight: prometheus.NewGauge(prometheus.GaugeOpts{
			Name:        "http_requests_in_flight",
			Help:        "Requests currently being served.",
			ConstLabels: labels,
		}),

		upstream: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name:        "upstream_requests_total",
			Help:        "Outbound calls to other services, by outcome.",
			ConstLabels: labels,
		}, []string{"upstream", "outcome"}),

		breaker: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name:        "circuit_breaker_open",
			Help:        "1 when a circuit breaker is open, 0 otherwise.",
			ConstLabels: labels,
		}, []string{"upstream"}),
	}

	reg.MustRegister(
		r.requests, r.duration, r.inFlight, r.upstream, r.breaker,
		// Go runtime and process metrics: the first thing anyone asks during an
		// incident is whether the pod is GC-thrashing or out of file
		// descriptors.
		collectors.NewGoCollector(),
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
	)
	return r
}

// Handler serves the exposition format at /metrics.
func (r *Registry) Handler() http.Handler {
	return promhttp.HandlerFor(r.reg, promhttp.HandlerOpts{
		// A scrape must never take the process down. Report the error in the
		// response body and keep serving.
		ErrorHandling: promhttp.ContinueOnError,
		// Managed Prometheus supports OpenMetrics, which carries exemplars —
		// the link from a latency spike to the trace that caused it.
		EnableOpenMetrics: true,
	})
}

// ObserveRequest records one served request.
//
// route is the *pattern*, not the concrete path. Recording "/v1/videos/9a2b-…"
// would mint a new time series per video and take Prometheus down — the
// classic cardinality explosion.
func (r *Registry) ObserveRequest(method, route string, status int, elapsed time.Duration) {
	r.requests.WithLabelValues(method, route, statusClass(status)).Inc()
	r.duration.WithLabelValues(method, route).Observe(elapsed.Seconds())
}

func (r *Registry) IncInFlight() { r.inFlight.Inc() }
func (r *Registry) DecInFlight() { r.inFlight.Dec() }

// ObserveUpstream records the outcome of an outbound call.
func (r *Registry) ObserveUpstream(upstream, outcome string) {
	r.upstream.WithLabelValues(upstream, outcome).Inc()
}

// SetBreakerOpen mirrors a circuit breaker's state, so an alert can fire on a
// dependency being cut off rather than on the symptoms downstream.
func (r *Registry) SetBreakerOpen(upstream string, open bool) {
	value := 0.0
	if open {
		value = 1.0
	}
	r.breaker.WithLabelValues(upstream).Set(value)
}

// statusClass buckets to 2xx/4xx/5xx.
//
// The exact code is in the logs; in metrics it multiplies series count for
// almost no analytical gain — nobody alerts on the difference between a 502
// and a 504, they alert on "5xx".
func statusClass(status int) string {
	switch {
	case status >= 500:
		return "5xx"
	case status >= 400:
		return "4xx"
	case status >= 300:
		return "3xx"
	default:
		return "2xx"
	}
}

// Status renders an exact code for the rare place one is wanted.
func Status(code int) string { return strconv.Itoa(code) }

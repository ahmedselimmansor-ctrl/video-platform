// Package problem implements RFC 9457 (problem+json) error responses and maps
// them onto gRPC status codes.
//
// One error vocabulary across HTTP and gRPC means a failure that starts in a Go
// service reaches the browser with the same machine-readable `type` it had at
// the source, rather than being flattened to a 500 somewhere in between.
package problem

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/ahmedselimmansor-ctrl/video-platform/services/pkg/log"
)

const baseTypeURI = "https://api.video-platform.app/errors/"

// Problem is the wire representation. It implements error so it can be returned
// directly from handlers.
type Problem struct {
	Type     string            `json:"type"`
	Title    string            `json:"title"`
	Status   int               `json:"status"`
	Detail   string            `json:"detail,omitempty"`
	Instance string            `json:"instance,omitempty"`
	TraceID  string            `json:"trace_id,omitempty"`
	Errors   map[string]string `json:"errors,omitempty"`
	// RetryAfter is in seconds; 0 means the error is not retryable.
	RetryAfter int `json:"retry_after,omitempty"`

	// cause is kept for server-side logging and never serialised — internal
	// error text must not leak to clients.
	cause error
}

func (p *Problem) Error() string {
	if p.Detail != "" {
		return fmt.Sprintf("%s: %s", p.Title, p.Detail)
	}
	return p.Title
}

func (p *Problem) Unwrap() error { return p.cause }

// WithCause attaches an underlying error for logging.
func (p *Problem) WithCause(err error) *Problem {
	c := *p
	c.cause = err
	return &c
}

// WithDetail returns a copy carrying a human-facing explanation.
func (p *Problem) WithDetail(format string, args ...any) *Problem {
	c := *p
	c.Detail = fmt.Sprintf(format, args...)
	return &c
}

// WithField adds a field-level validation error.
func (p *Problem) WithField(field, message string) *Problem {
	c := *p
	c.Errors = make(map[string]string, len(p.Errors)+1)
	for k, v := range p.Errors {
		c.Errors[k] = v
	}
	c.Errors[field] = message
	return &c
}

// WithRetryAfter marks the problem retryable after n seconds.
func (p *Problem) WithRetryAfter(seconds int) *Problem {
	c := *p
	c.RetryAfter = seconds
	return &c
}

func New(reason, title string, statusCode int) *Problem {
	return &Problem{Type: baseTypeURI + reason, Title: title, Status: statusCode}
}

// The catalogue. `reason` slugs are stable API surface — clients switch on
// them, so renaming one is a breaking change.
var (
	ErrBadRequest      = New("bad-request", "Malformed request", http.StatusBadRequest)
	ErrValidation      = New("validation-failed", "Validation failed", http.StatusUnprocessableEntity)
	ErrUnauthorized    = New("unauthorized", "Authentication required", http.StatusUnauthorized)
	ErrForbidden       = New("forbidden", "Not permitted", http.StatusForbidden)
	ErrNotFound        = New("not-found", "Resource not found", http.StatusNotFound)
	ErrConflict        = New("conflict", "Conflicting state", http.StatusConflict)
	ErrIdempotencyBusy = New("idempotency-in-flight", "A request with this key is in flight", http.StatusConflict)
	ErrQuotaExceeded   = New("quota-exceeded", "Quota exceeded", http.StatusTooManyRequests)
	ErrRateLimited     = New("rate-limited", "Too many requests", http.StatusTooManyRequests)
	ErrPayloadTooLarge = New("payload-too-large", "Payload too large", http.StatusRequestEntityTooLarge)
	ErrUnsupportedType = New("unsupported-media-type", "Unsupported media type", http.StatusUnsupportedMediaType)
	ErrInternal        = New("internal", "Internal server error", http.StatusInternalServerError)
	ErrUnavailable     = New("unavailable", "Dependency unavailable", http.StatusServiceUnavailable)
	ErrDeadline        = New("deadline-exceeded", "Request took too long", http.StatusGatewayTimeout)
)

// Write serialises p as application/problem+json.
//
// A 5xx also logs its underlying cause. Without that the response says
// "internal error" and so does the access log, leaving nothing anywhere that
// explains what actually failed — which turns a one-line SQL bug into an
// afternoon of guessing.
func Write(w http.ResponseWriter, r *http.Request, err error) {
	p := From(err)
	if p.Instance == "" && r != nil {
		p.Instance = r.URL.Path
	}

	if p.Status >= http.StatusInternalServerError && p.cause != nil {
		attrs := []any{
			slog.String("error", p.cause.Error()),
			slog.String("problem_type", p.Type),
		}
		if r != nil {
			attrs = append(attrs,
				slog.String("method", r.Method),
				slog.String("path", r.URL.Path))
		}

		logger := slog.Default()
		if r != nil {
			logger = log.FromContext(r.Context())
		}
		logger.Error("internal error serving request", attrs...)
	}

	w.Header().Set("Content-Type", "application/problem+json")
	if p.RetryAfter > 0 {
		w.Header().Set("Retry-After", fmt.Sprintf("%d", p.RetryAfter))
	}
	w.WriteHeader(p.Status)
	_ = json.NewEncoder(w).Encode(p)
}

// From converts any error into a Problem, defaulting to 500 so an unexpected
// error can never accidentally serialise its internals to a client.
func From(err error) *Problem {
	if err == nil {
		return ErrInternal
	}
	var p *Problem
	if errors.As(err, &p) {
		return p
	}
	return ErrInternal.WithCause(err)
}

// GRPCStatus lets Problem travel over gRPC with a sensible code.
func (p *Problem) GRPCStatus() *status.Status {
	return status.New(httpToGRPC(p.Status), p.Error())
}

func httpToGRPC(code int) codes.Code {
	switch code {
	case http.StatusBadRequest:
		return codes.InvalidArgument
	case http.StatusUnauthorized:
		return codes.Unauthenticated
	case http.StatusForbidden:
		return codes.PermissionDenied
	case http.StatusNotFound:
		return codes.NotFound
	case http.StatusConflict:
		return codes.Aborted
	case http.StatusUnprocessableEntity:
		return codes.InvalidArgument
	case http.StatusTooManyRequests:
		return codes.ResourceExhausted
	case http.StatusRequestEntityTooLarge:
		return codes.InvalidArgument
	case http.StatusServiceUnavailable:
		return codes.Unavailable
	case http.StatusGatewayTimeout:
		return codes.DeadlineExceeded
	default:
		return codes.Internal
	}
}

// FromGRPC maps an inbound gRPC error back into a Problem, so a failure that
// crosses a service boundary keeps its shape.
func FromGRPC(err error) *Problem {
	if err == nil {
		return nil
	}
	st, ok := status.FromError(err)
	if !ok {
		return ErrInternal.WithCause(err)
	}
	switch st.Code() {
	case codes.InvalidArgument, codes.OutOfRange:
		return ErrBadRequest.WithDetail("%s", st.Message()).WithCause(err)
	case codes.Unauthenticated:
		return ErrUnauthorized.WithCause(err)
	case codes.PermissionDenied:
		return ErrForbidden.WithCause(err)
	case codes.NotFound:
		return ErrNotFound.WithCause(err)
	case codes.AlreadyExists, codes.Aborted:
		return ErrConflict.WithDetail("%s", st.Message()).WithCause(err)
	case codes.ResourceExhausted:
		return ErrRateLimited.WithCause(err)
	case codes.DeadlineExceeded:
		return ErrDeadline.WithCause(err)
	case codes.Unavailable:
		return ErrUnavailable.WithCause(err)
	default:
		return ErrInternal.WithCause(err)
	}
}

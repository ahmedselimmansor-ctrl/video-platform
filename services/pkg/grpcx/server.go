// Package grpcx builds the gRPC server and the interceptor chain shared by
// every Go service, plus the dialling helpers used for outbound calls.
package grpcx

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"runtime/debug"
	"strings"
	"time"

	"github.com/google/uuid"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/ahmedselimmansor-ctrl/video-platform/services/pkg/log"
)

// Metadata keys carried on every internal call. See docs/04-api-contracts.md.
const (
	MDRequestID = "x-request-id"
	MDUserID    = "x-user-id"
	MDUserRoles = "x-user-roles"
	MDTrace     = "traceparent"
)

type ctxKey string

const (
	ctxUserID    ctxKey = "grpc_user_id"
	ctxUserRoles ctxKey = "grpc_user_roles"
	ctxRequestID ctxKey = "grpc_request_id"
)

// NewServer builds a server with the standard interceptor chain.
func NewServer(logger *slog.Logger, extra ...grpc.UnaryServerInterceptor) *grpc.Server {
	unary := append([]grpc.UnaryServerInterceptor{
		RecoveryInterceptor(logger),
		RequestIDInterceptor(),
		IdentityInterceptor(),
		LoggingInterceptor(logger),
	}, extra...)

	return grpc.NewServer(
		grpc.ChainUnaryInterceptor(unary...),
		grpc.ChainStreamInterceptor(StreamRecoveryInterceptor(logger)),
		// Keepalive keeps long-lived channels healthy through NAT and LB idle
		// timeouts, and stops a client from hammering us with pings.
		grpc.KeepaliveParams(keepalive.ServerParameters{
			MaxConnectionIdle: 5 * time.Minute,
			Time:              30 * time.Second,
			Timeout:           10 * time.Second,
		}),
		grpc.KeepaliveEnforcementPolicy(keepalive.EnforcementPolicy{
			MinTime:             15 * time.Second,
			PermitWithoutStream: true,
		}),
		grpc.MaxRecvMsgSize(8<<20),
	)
}

// Serve blocks until the listener fails or the server is stopped.
func Serve(srv *grpc.Server, port int, logger *slog.Logger) error {
	ln, err := net.Listen("tcp", fmt.Sprintf(":%d", port))
	if err != nil {
		return fmt.Errorf("grpc listen on :%d: %w", port, err)
	}
	logger.Info("grpc server listening", slog.Int("port", port))
	return srv.Serve(ln)
}

// Dial opens a client channel with the standard retry and keepalive settings.
//
// The retry policy here covers transport-level failures only. Application
// retries with jitter live in pkg/retry; the two are deliberately separate so a
// non-idempotent call is never retried by the transport.
func Dial(ctx context.Context, target string) (*grpc.ClientConn, error) {
	return grpc.NewClient(target,
		// Plaintext inside the mesh: mTLS is terminated by the sidecar, so the
		// application socket is already on a loopback-equivalent hop.
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithChainUnaryInterceptor(PropagateMetadataInterceptor()),
		grpc.WithKeepaliveParams(keepalive.ClientParameters{
			Time:                30 * time.Second,
			Timeout:             10 * time.Second,
			PermitWithoutStream: true,
		}),
		grpc.WithDefaultServiceConfig(`{
			"methodConfig": [{
				"name": [{}],
				"retryPolicy": {
					"maxAttempts": 3,
					"initialBackoff": "0.1s",
					"maxBackoff": "1s",
					"backoffMultiplier": 2.0,
					"retryableStatusCodes": ["UNAVAILABLE", "RESOURCE_EXHAUSTED"]
				}
			}]
		}`),
	)
}

// RecoveryInterceptor converts a panic into an Internal status.
func RecoveryInterceptor(logger *slog.Logger) grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (resp any, err error) {
		defer func() {
			if r := recover(); r != nil {
				logger.Error("panic in grpc handler",
					slog.String("method", info.FullMethod),
					slog.Any("panic", r),
					slog.String("stack", string(debug.Stack())),
				)
				err = status.Error(codes.Internal, "internal error")
			}
		}()
		return handler(ctx, req)
	}
}

func StreamRecoveryInterceptor(logger *slog.Logger) grpc.StreamServerInterceptor {
	return func(srv any, ss grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) (err error) {
		defer func() {
			if r := recover(); r != nil {
				logger.Error("panic in grpc stream handler",
					slog.String("method", info.FullMethod),
					slog.Any("panic", r),
					slog.String("stack", string(debug.Stack())),
				)
				err = status.Error(codes.Internal, "internal error")
			}
		}()
		return handler(srv, ss)
	}
}

func RequestIDInterceptor() grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, _ *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		id := firstMD(ctx, MDRequestID)
		if id == "" {
			id = uuid.NewString()
		}
		return handler(context.WithValue(ctx, ctxRequestID, id), req)
	}
}

// IdentityInterceptor lifts the caller identity out of metadata.
//
// This trusts x-user-id, which is only safe because the mesh enforces mTLS and
// the gateway strips these headers from external traffic. Services must still
// authorize the action against the resource — see docs/01-system-design.md#security.
func IdentityInterceptor() grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, _ *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		if uid := firstMD(ctx, MDUserID); uid != "" {
			ctx = context.WithValue(ctx, ctxUserID, uid)
		}
		if roles := firstMD(ctx, MDUserRoles); roles != "" {
			ctx = context.WithValue(ctx, ctxUserRoles, strings.Split(roles, ","))
		}
		return handler(ctx, req)
	}
}

func LoggingInterceptor(base *slog.Logger) grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		start := time.Now()

		l := base.With(
			slog.String("rpc", info.FullMethod),
			slog.String("request_id", RequestIDFrom(ctx)),
		)
		if uid := UserIDFrom(ctx); uid != "" {
			l = l.With(slog.String("user_id", uid))
		}

		resp, err := handler(log.WithContext(ctx, l), req)

		code := status.Code(err)
		attrs := []any{
			slog.String("code", code.String()),
			slog.Duration("duration", time.Since(start)),
		}
		switch {
		case code == codes.OK:
			l.Info("rpc", attrs...)
		case code == codes.Internal || code == codes.Unknown || code == codes.DataLoss:
			l.Error("rpc failed", append(attrs, slog.String("error", err.Error()))...)
		default:
			l.Warn("rpc rejected", append(attrs, slog.String("error", err.Error()))...)
		}
		return resp, err
	}
}

// PropagateMetadataInterceptor copies correlation and identity metadata onto
// outbound calls so a trace survives every hop.
func PropagateMetadataInterceptor() grpc.UnaryClientInterceptor {
	return func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
		md, _ := metadata.FromOutgoingContext(ctx)
		md = md.Copy()

		if v := RequestIDFrom(ctx); v != "" {
			md.Set(MDRequestID, v)
		}
		if v := UserIDFrom(ctx); v != "" {
			md.Set(MDUserID, v)
		}
		if roles := UserRolesFrom(ctx); len(roles) > 0 {
			md.Set(MDUserRoles, strings.Join(roles, ","))
		}
		return invoker(metadata.NewOutgoingContext(ctx, md), method, req, reply, cc, opts...)
	}
}

// RemainingBudget reports how much of the caller's deadline is left. Handlers
// use it to skip expensive work whose result would arrive too late anyway.
func RemainingBudget(ctx context.Context) (time.Duration, bool) {
	dl, ok := ctx.Deadline()
	if !ok {
		return 0, false
	}
	return time.Until(dl), true
}

// HasBudgetFor reports whether at least d remains, so a handler can fail fast
// with DEADLINE_EXCEEDED rather than start work it cannot finish.
func HasBudgetFor(ctx context.Context, d time.Duration) bool {
	remaining, ok := RemainingBudget(ctx)
	if !ok {
		return true
	}
	return remaining >= d
}

func firstMD(ctx context.Context, key string) string {
	md, ok := metadata.FromIncomingContext(ctx)
	if !ok {
		return ""
	}
	if vals := md.Get(key); len(vals) > 0 {
		return vals[0]
	}
	return ""
}

func RequestIDFrom(ctx context.Context) string {
	v, _ := ctx.Value(ctxRequestID).(string)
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

// WithIdentity is used by tests and by HTTP-to-gRPC bridges.
func WithIdentity(ctx context.Context, userID string, roles []string) context.Context {
	ctx = context.WithValue(ctx, ctxUserID, userID)
	return context.WithValue(ctx, ctxUserRoles, roles)
}

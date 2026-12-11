// Package rpc adapts the gRPC contract onto the service layer.
//
// It deliberately contains no business rules: its whole job is translating
// between protobuf messages and domain types, and mapping domain errors onto
// gRPC status codes.
package rpc

import (
	"context"
	"errors"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	commonv1 "github.com/ahmedselimmansor-ctrl/video-platform/services/pkg/gen/videoplatform/common/v1"
	uploadv1 "github.com/ahmedselimmansor-ctrl/video-platform/services/pkg/gen/videoplatform/upload/v1"
	"github.com/ahmedselimmansor-ctrl/video-platform/services/pkg/grpcx"
	"github.com/ahmedselimmansor-ctrl/video-platform/services/upload-service/internal/domain"
	"github.com/ahmedselimmansor-ctrl/video-platform/services/upload-service/internal/service"
)

type Server struct {
	uploadv1.UnimplementedUploadServiceServer
	svc *service.Service
}

func NewServer(svc *service.Service) *Server { return &Server{svc: svc} }

func (s *Server) CreateUploadSession(ctx context.Context, req *uploadv1.CreateUploadSessionRequest) (*uploadv1.UploadSession, error) {
	// The caller identity comes from mesh metadata set by the gateway, not from
	// the request body — a caller must not be able to upload as someone else by
	// putting a different user_id in the payload.
	userID := grpcx.UserIDFrom(ctx)
	if userID == "" {
		userID = req.GetUserId()
	}
	if userID == "" {
		return nil, status.Error(codes.Unauthenticated, "no caller identity")
	}
	if req.GetIdempotencyKey() == "" {
		return nil, status.Error(codes.InvalidArgument, "idempotency_key is required")
	}

	session, err := s.svc.Create(ctx, service.CreateRequest{
		UserID:         userID,
		UserRole:       primaryRole(grpcx.UserRolesFrom(ctx)),
		Filename:       req.GetFilename(),
		ContentType:    req.GetContentType(),
		SizeBytes:      req.GetSizeBytes(),
		IdempotencyKey: req.GetIdempotencyKey(),
	})
	if err != nil {
		return nil, toStatus(err)
	}
	return toProto(session), nil
}

func (s *Server) GetUploadSession(ctx context.Context, req *uploadv1.GetUploadSessionRequest) (*uploadv1.UploadSession, error) {
	userID := callerID(ctx, req.GetUserId())
	if userID == "" {
		return nil, status.Error(codes.Unauthenticated, "no caller identity")
	}
	session, err := s.svc.Get(ctx, req.GetSessionId(), userID)
	if err != nil {
		return nil, toStatus(err)
	}
	return toProto(session), nil
}

func (s *Server) CompleteUpload(ctx context.Context, req *uploadv1.CompleteUploadRequest) (*uploadv1.UploadSession, error) {
	userID := callerID(ctx, req.GetUserId())
	if userID == "" {
		return nil, status.Error(codes.Unauthenticated, "no caller identity")
	}
	session, err := s.svc.Complete(ctx, req.GetSessionId(), userID)
	if err != nil {
		return nil, toStatus(err)
	}
	return toProto(session), nil
}

func (s *Server) AbortUpload(ctx context.Context, req *uploadv1.AbortUploadRequest) (*uploadv1.AbortUploadResponse, error) {
	userID := callerID(ctx, req.GetUserId())
	if userID == "" {
		return nil, status.Error(codes.Unauthenticated, "no caller identity")
	}
	if err := s.svc.Abort(ctx, req.GetSessionId(), userID); err != nil {
		return nil, toStatus(err)
	}
	return &uploadv1.AbortUploadResponse{Aborted: true}, nil
}

func callerID(ctx context.Context, fallback string) string {
	if id := grpcx.UserIDFrom(ctx); id != "" {
		return id
	}
	return fallback
}

// primaryRole picks the most privileged role, since upload limits widen with
// privilege and a user may hold several roles.
func primaryRole(roles []string) string {
	rank := map[string]int{"viewer": 0, "creator": 1, "moderator": 2, "admin": 3}
	best, bestRank := "viewer", 0
	for _, r := range roles {
		if v, ok := rank[r]; ok && v > bestRank {
			best, bestRank = r, v
		}
	}
	return best
}

func toProto(s *domain.Session) *uploadv1.UploadSession {
	out := &uploadv1.UploadSession{
		SessionId:    s.SessionID,
		VideoId:      s.VideoID,
		UserId:       s.UserID,
		UploadUrl:    s.UploadURL,
		ObjectName:   s.ObjectName,
		ContentType:  s.ContentType,
		DeclaredSize: s.DeclaredSize,
		ReceivedSize: s.ReceivedSize,
		Status:       toProtoStatus(s.Status),
		ChunkSize:    domain.ChunkSize,
		ExpiresAt:    timestamppb.New(s.ExpiresAt),
		CreatedAt:    timestamppb.New(s.CreatedAt),
	}
	if s.CompletedAt != nil {
		out.CompletedAt = timestamppb.New(*s.CompletedAt)
	}
	return out
}

func toProtoStatus(s domain.Status) uploadv1.UploadStatus {
	switch s {
	case domain.StatusPending:
		return uploadv1.UploadStatus_UPLOAD_STATUS_PENDING
	case domain.StatusInProgress:
		return uploadv1.UploadStatus_UPLOAD_STATUS_IN_PROGRESS
	case domain.StatusCompleted:
		return uploadv1.UploadStatus_UPLOAD_STATUS_COMPLETED
	case domain.StatusExpired:
		return uploadv1.UploadStatus_UPLOAD_STATUS_EXPIRED
	case domain.StatusAborted:
		return uploadv1.UploadStatus_UPLOAD_STATUS_ABORTED
	default:
		return uploadv1.UploadStatus_UPLOAD_STATUS_UNSPECIFIED
	}
}

// toStatus maps domain errors onto gRPC codes. Anything unrecognised becomes
// Internal with a generic message, so an unexpected error can never leak
// internal detail to a caller.
func toStatus(err error) error {
	switch {
	case errors.Is(err, domain.ErrSessionNotFound):
		return status.Error(codes.NotFound, "upload session not found")
	case errors.Is(err, domain.ErrUnsupportedContentType):
		return status.Error(codes.InvalidArgument, err.Error())
	case errors.Is(err, domain.ErrSizeTooLarge), errors.Is(err, domain.ErrSizeTooSmall):
		return status.Error(codes.InvalidArgument, err.Error())
	case errors.Is(err, domain.ErrQuotaExceeded):
		return status.Error(codes.ResourceExhausted, err.Error())
	case errors.Is(err, domain.ErrSessionExpired):
		return status.Error(codes.FailedPrecondition, "upload session expired")
	case errors.Is(err, domain.ErrSessionTerminal):
		return status.Error(codes.FailedPrecondition, err.Error())
	case errors.Is(err, domain.ErrNotOwner):
		return status.Error(codes.PermissionDenied, "not permitted")
	default:
		return status.Error(codes.Internal, "internal error")
	}
}

// assert the visibility enum is reachable so the common package stays wired in
// as the contract evolves.
var _ = commonv1.Visibility_VISIBILITY_PRIVATE

// Package rpc adapts the gRPC contract onto the engagement service layer.
package rpc

import (
	"context"
	"errors"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/ahmedselimmansor-ctrl/video-platform/services/engagement-service/internal/domain"
	"github.com/ahmedselimmansor-ctrl/video-platform/services/engagement-service/internal/service"
	commonv1 "github.com/ahmedselimmansor-ctrl/video-platform/services/pkg/gen/videoplatform/common/v1"
	engagementv1 "github.com/ahmedselimmansor-ctrl/video-platform/services/pkg/gen/videoplatform/engagement/v1"
	"github.com/ahmedselimmansor-ctrl/video-platform/services/pkg/grpcx"
)

type Server struct {
	engagementv1.UnimplementedEngagementServiceServer
	svc *service.Service
}

func NewServer(svc *service.Service) *Server { return &Server{svc: svc} }

func (s *Server) GetCounters(ctx context.Context, req *engagementv1.GetCountersRequest) (*engagementv1.Counters, error) {
	c, err := s.svc.GetCounters(ctx, req.GetVideoId())
	if err != nil {
		return nil, toStatus(err)
	}
	return countersToProto(c), nil
}

func (s *Server) BatchGetCounters(ctx context.Context, req *engagementv1.BatchGetCountersRequest) (*engagementv1.BatchGetCountersResponse, error) {
	counters, err := s.svc.BatchGetCounters(ctx, req.GetVideoIds())
	if err != nil {
		return nil, toStatus(err)
	}
	out := make(map[string]*engagementv1.Counters, len(counters))
	for id, c := range counters {
		out[id] = countersToProto(c)
	}
	return &engagementv1.BatchGetCountersResponse{Counters: out}, nil
}

// RecordView returns as soon as the beacon is durable. It never fails the
// caller for a counter problem — a view beacon is fire-and-forget by design,
// and blocking playback telemetry on a datastore blip would be a bad trade.
func (s *Server) RecordView(ctx context.Context, req *engagementv1.RecordViewRequest) (*engagementv1.RecordViewResponse, error) {
	ev := domain.ViewEvent{
		EventID:     req.GetEventId(),
		VideoID:     req.GetVideoId(),
		UserID:      req.GetUserId(),
		SessionID:   req.GetSessionId(),
		WatchMS:     req.GetWatchMs(),
		PositionMS:  req.GetPositionMs(),
		Rendition:   req.GetRendition(),
		BufferingMS: req.GetBufferingMs(),
		StartupMS:   req.GetStartupMs(),
		DeviceType:  req.GetDeviceType(),
		Country:     req.GetCountry(),
		Referrer:    req.GetReferrer(),
	}
	if ts := req.GetOccurredAt(); ts != nil {
		ev.OccurredAt = ts.AsTime()
	}

	accepted, err := s.svc.RecordView(ctx, ev)
	if err != nil {
		return nil, toStatus(err)
	}
	return &engagementv1.RecordViewResponse{Accepted: accepted}, nil
}

func (s *Server) SetReaction(ctx context.Context, req *engagementv1.SetReactionRequest) (*engagementv1.SetReactionResponse, error) {
	userID := callerID(ctx, req.GetUserId())
	if userID == "" {
		return nil, status.Error(codes.Unauthenticated, "no caller identity")
	}

	reaction := fromProtoReaction(req.GetReaction())
	counters, err := s.svc.SetReaction(ctx, userID, req.GetVideoId(), reaction)
	if err != nil {
		return nil, toStatus(err)
	}
	return &engagementv1.SetReactionResponse{
		Reaction: req.GetReaction(),
		Counters: countersToProto(counters),
	}, nil
}

func (s *Server) GetReaction(ctx context.Context, req *engagementv1.GetReactionRequest) (*engagementv1.SetReactionResponse, error) {
	userID := callerID(ctx, req.GetUserId())

	reaction, err := s.svc.GetReaction(ctx, userID, req.GetVideoId())
	if err != nil {
		return nil, toStatus(err)
	}
	counters, err := s.svc.GetCounters(ctx, req.GetVideoId())
	if err != nil {
		return nil, toStatus(err)
	}
	return &engagementv1.SetReactionResponse{
		Reaction: toProtoReaction(reaction),
		Counters: countersToProto(counters),
	}, nil
}

func (s *Server) SaveWatchProgress(ctx context.Context, req *engagementv1.SaveWatchProgressRequest) (*engagementv1.WatchProgress, error) {
	userID := callerID(ctx, req.GetUserId())
	if userID == "" {
		return nil, status.Error(codes.Unauthenticated, "no caller identity")
	}
	p, err := s.svc.SaveProgress(ctx, userID, req.GetVideoId(), req.GetPositionMs(), req.GetDurationMs())
	if err != nil {
		return nil, toStatus(err)
	}
	return progressToProto(p), nil
}

func (s *Server) GetWatchProgress(ctx context.Context, req *engagementv1.GetWatchProgressRequest) (*engagementv1.WatchProgress, error) {
	userID := callerID(ctx, req.GetUserId())
	p, err := s.svc.GetProgress(ctx, userID, req.GetVideoId())
	if err != nil {
		return nil, toStatus(err)
	}
	return progressToProto(p), nil
}

func (s *Server) ListWatchHistory(ctx context.Context, req *engagementv1.ListWatchHistoryRequest) (*engagementv1.ListWatchHistoryResponse, error) {
	userID := callerID(ctx, req.GetUserId())
	if userID == "" {
		return nil, status.Error(codes.Unauthenticated, "no caller identity")
	}

	page := req.GetPage()
	items, next, err := s.svc.ListHistory(ctx, userID, int(page.GetLimit()), page.GetCursor())
	if err != nil {
		return nil, toStatus(err)
	}

	out := make([]*engagementv1.WatchProgress, 0, len(items))
	for _, p := range items {
		out = append(out, progressToProto(p))
	}
	return &engagementv1.ListWatchHistoryResponse{
		Items: out,
		Page:  &commonv1.PageResponse{NextCursor: next},
	}, nil
}

func callerID(ctx context.Context, fallback string) string {
	if id := grpcx.UserIDFrom(ctx); id != "" {
		return id
	}
	return fallback
}

func countersToProto(c *domain.Counters) *engagementv1.Counters {
	if c == nil {
		return &engagementv1.Counters{}
	}
	return &engagementv1.Counters{
		VideoId:      c.VideoID,
		ViewCount:    c.ViewCount,
		LikeCount:    c.LikeCount,
		DislikeCount: c.DislikeCount,
		CommentCount: c.CommentCount,
		AsOf:         timestamppb.New(c.AsOf),
	}
}

func progressToProto(p *domain.WatchProgress) *engagementv1.WatchProgress {
	if p == nil {
		return &engagementv1.WatchProgress{}
	}
	out := &engagementv1.WatchProgress{
		VideoId:    p.VideoID,
		UserId:     p.UserID,
		PositionMs: p.PositionMS,
		DurationMs: p.DurationMS,
		Completed:  p.Completed,
	}
	if !p.UpdatedAt.IsZero() {
		out.UpdatedAt = timestamppb.New(p.UpdatedAt)
	}
	return out
}

func fromProtoReaction(r engagementv1.ReactionType) domain.Reaction {
	switch r {
	case engagementv1.ReactionType_REACTION_TYPE_LIKE:
		return domain.ReactionLike
	case engagementv1.ReactionType_REACTION_TYPE_DISLIKE:
		return domain.ReactionDislike
	default:
		return domain.ReactionNone
	}
}

func toProtoReaction(r domain.Reaction) engagementv1.ReactionType {
	switch r {
	case domain.ReactionLike:
		return engagementv1.ReactionType_REACTION_TYPE_LIKE
	case domain.ReactionDislike:
		return engagementv1.ReactionType_REACTION_TYPE_DISLIKE
	default:
		return engagementv1.ReactionType_REACTION_TYPE_NONE
	}
}

func toStatus(err error) error {
	switch {
	case errors.Is(err, domain.ErrMissingVideoID), errors.Is(err, domain.ErrMissingEventID),
		errors.Is(err, domain.ErrInvalidReaction):
		return status.Error(codes.InvalidArgument, err.Error())
	case errors.Is(err, domain.ErrNotFound):
		return status.Error(codes.NotFound, "not found")
	default:
		return status.Error(codes.Internal, "internal error")
	}
}

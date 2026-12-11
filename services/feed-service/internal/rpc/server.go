// Package rpc adapts the gRPC contract onto the feed service layer.
package rpc

import (
	"context"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/ahmedselimmansor-ctrl/video-platform/services/feed-service/internal/fanout"
	"github.com/ahmedselimmansor-ctrl/video-platform/services/feed-service/internal/service"
	commonv1 "github.com/ahmedselimmansor-ctrl/video-platform/services/pkg/gen/videoplatform/common/v1"
	feedv1 "github.com/ahmedselimmansor-ctrl/video-platform/services/pkg/gen/videoplatform/feed/v1"
	"github.com/ahmedselimmansor-ctrl/video-platform/services/pkg/grpcx"
)

type Server struct {
	feedv1.UnimplementedFeedServiceServer
	svc *service.Service
}

func NewServer(svc *service.Service) *Server { return &Server{svc: svc} }

// GetHomeFeed streams so the client can render the first cards while the tail
// is still being assembled.
func (s *Server) GetHomeFeed(req *feedv1.GetHomeFeedRequest, stream feedv1.FeedService_GetHomeFeedServer) error {
	ctx := stream.Context()

	userID := req.GetUserId()
	if id := grpcx.UserIDFrom(ctx); id != "" {
		userID = id
	}
	if userID == "" {
		return status.Error(codes.Unauthenticated, "no caller identity")
	}

	page := req.GetPage()
	items, _, err := s.svc.HomeFeed(ctx, userID, int(page.GetLimit()), page.GetCursor())
	if err != nil {
		return status.Error(codes.Internal, "could not assemble feed")
	}

	for _, it := range items {
		// Stop as soon as the client goes away rather than serialising the rest
		// of a page nobody will read.
		if err := ctx.Err(); err != nil {
			return status.FromContextError(err).Err()
		}
		if err := stream.Send(itemToProto(it)); err != nil {
			return err
		}
	}
	return nil
}

func (s *Server) GetSubscriptionFeed(ctx context.Context, req *feedv1.GetSubscriptionFeedRequest) (*feedv1.GetSubscriptionFeedResponse, error) {
	userID := callerID(ctx, req.GetUserId())
	if userID == "" {
		return nil, status.Error(codes.Unauthenticated, "no caller identity")
	}

	page := req.GetPage()
	items, next, err := s.svc.SubscriptionFeed(ctx, userID, int(page.GetLimit()), page.GetCursor())
	if err != nil {
		return nil, status.Error(codes.Internal, "could not assemble feed")
	}
	return &feedv1.GetSubscriptionFeedResponse{
		Items: itemsToProto(items),
		Page:  &commonv1.PageResponse{NextCursor: next},
	}, nil
}

func (s *Server) GetTrending(ctx context.Context, req *feedv1.GetTrendingRequest) (*feedv1.GetTrendingResponse, error) {
	// Trending is identical for everyone in a country — no viewer context, no
	// ranking pass, and cacheable at the edge.
	page := req.GetPage()
	items, next, err := s.svc.Trending(ctx, req.GetCountry(), int(page.GetLimit()), page.GetCursor())
	if err != nil {
		return nil, status.Error(codes.Internal, "could not assemble trending")
	}
	return &feedv1.GetTrendingResponse{
		Items: itemsToProto(items),
		Page:  &commonv1.PageResponse{NextCursor: next},
	}, nil
}

func (s *Server) FanOut(ctx context.Context, req *feedv1.FanOutRequest) (*feedv1.FanOutResponse, error) {
	if req.GetVideoId() == "" || req.GetOwnerId() == "" {
		return nil, status.Error(codes.InvalidArgument, "video_id and owner_id are required")
	}

	item := fanout.Item{
		VideoID: req.GetVideoId(),
		OwnerID: req.GetOwnerId(),
		Reason:  "subscription",
	}
	if ts := req.GetPublishedAt(); ts != nil {
		item.PublishedAt = ts.AsTime()
	}

	res, err := s.svc.FanOut(ctx, req.GetOwnerId(), item)
	if err != nil {
		// Report progress even on failure: a partial fan-out means some
		// subscribers have the item and the caller needs to know to retry.
		return &feedv1.FanOutResponse{
			SubscribersWritten: res.SubscribersWritten,
			UsedReadFanout:     res.UsedReadFanout,
		}, status.Error(codes.Unavailable, err.Error())
	}
	return &feedv1.FanOutResponse{
		SubscribersWritten: res.SubscribersWritten,
		UsedReadFanout:     res.UsedReadFanout,
	}, nil
}

func (s *Server) Subscribe(ctx context.Context, req *feedv1.SubscribeRequest) (*feedv1.SubscribeResponse, error) {
	subscriberID := callerID(ctx, req.GetSubscriberId())
	if subscriberID == "" {
		return nil, status.Error(codes.Unauthenticated, "no caller identity")
	}

	count, err := s.svc.Subscribe(ctx, subscriberID, req.GetChannelId(), req.GetNotify())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	return &feedv1.SubscribeResponse{Subscribed: true, SubscriberCount: count}, nil
}

func (s *Server) Unsubscribe(ctx context.Context, req *feedv1.UnsubscribeRequest) (*feedv1.SubscribeResponse, error) {
	subscriberID := callerID(ctx, req.GetSubscriberId())
	if subscriberID == "" {
		return nil, status.Error(codes.Unauthenticated, "no caller identity")
	}

	count, err := s.svc.Unsubscribe(ctx, subscriberID, req.GetChannelId())
	if err != nil {
		return nil, status.Error(codes.Internal, "could not unsubscribe")
	}
	return &feedv1.SubscribeResponse{Subscribed: false, SubscriberCount: count}, nil
}

func callerID(ctx context.Context, fallback string) string {
	if id := grpcx.UserIDFrom(ctx); id != "" {
		return id
	}
	return fallback
}

func itemsToProto(items []fanout.Item) []*feedv1.FeedItem {
	out := make([]*feedv1.FeedItem, 0, len(items))
	for _, it := range items {
		out = append(out, itemToProto(it))
	}
	return out
}

func itemToProto(it fanout.Item) *feedv1.FeedItem {
	out := &feedv1.FeedItem{
		VideoId:    it.VideoID,
		OwnerId:    it.OwnerID,
		Title:      it.Title,
		DurationMs: it.DurationMS,
		ViewCount:  it.ViewCount,
		Reason:     reasonToProto(it.Reason),
		Score:      it.Score,
	}
	if it.ThumbnailURL != "" {
		out.Thumbnails = &commonv1.ImageSet{DefaultUrl: it.ThumbnailURL}
	}
	if !it.PublishedAt.IsZero() {
		out.PublishedAt = timestamppb.New(it.PublishedAt)
	}
	return out
}

func reasonToProto(reason string) feedv1.FeedReason {
	switch reason {
	case "subscription":
		return feedv1.FeedReason_FEED_REASON_SUBSCRIPTION
	case "recommended":
		return feedv1.FeedReason_FEED_REASON_RECOMMENDED
	case "trending":
		return feedv1.FeedReason_FEED_REASON_TRENDING
	case "continue_watching":
		return feedv1.FeedReason_FEED_REASON_CONTINUE_WATCHING
	case "similar":
		return feedv1.FeedReason_FEED_REASON_SIMILAR_TO_WATCHED
	default:
		return feedv1.FeedReason_FEED_REASON_UNSPECIFIED
	}
}

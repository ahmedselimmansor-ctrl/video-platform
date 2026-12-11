// Package fanout implements the hybrid feed materialisation strategy.
//
// Fan-out-on-write is right until a channel has millions of subscribers, at
// which point one upload becomes millions of row writes and a popular creator
// can stall the whole pipeline. Fan-out-on-read is right for those channels but
// wrong for everyone else, because merging thousands of small channels at query
// time is slow and cannot be cached usefully.
//
// So the strategy is chosen per channel, by subscriber count.
package fanout

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/ahmedselimmansor-ctrl/video-platform/services/pkg/log"
)

// DefaultThreshold is the subscriber count above which a channel switches to
// read-time fan-out. It is configurable (FEED_FANOUT_THRESHOLD) so it can be
// tuned against real traffic without a code change.
const DefaultThreshold int64 = 100_000

// BatchSize bounds how many subscriber rows are written per batch. Large enough
// to amortise round trips, small enough that one batch failing does not lose
// much work.
const BatchSize = 500

// Item is a denormalised feed entry — enough to render a card without a
// metadata round-trip.
type Item struct {
	VideoID      string
	OwnerID      string
	Title        string
	ThumbnailURL string
	DurationMS   int64
	ViewCount    int64
	PublishedAt  time.Time
	Reason       string
	Score        float64
}

// SubscriberSource enumerates a channel's subscribers.
type SubscriberSource interface {
	CountSubscribers(ctx context.Context, channelID string) (int64, error)
	// EachSubscriberBatch calls fn with successive batches. Streaming rather
	// than returning a slice keeps a 10-million-subscriber channel from
	// materialising 10 million IDs in memory.
	EachSubscriberBatch(ctx context.Context, channelID string, batchSize int, fn func([]string) error) error
}

// FeedWriter materialises feed rows.
type FeedWriter interface {
	WriteBatch(ctx context.Context, userIDs []string, item Item) error
	// MarkCelebrityUpload records the upload against the channel so read-time
	// fan-out can find it without scanning every subscriber's feed.
	MarkCelebrityUpload(ctx context.Context, channelID string, item Item) error
}

type Fanner struct {
	subs      SubscriberSource
	writer    FeedWriter
	threshold int64
	// concurrency bounds parallel batch writes so a single upload cannot
	// saturate the datastore and starve the read path.
	concurrency int
}

type Options struct {
	Threshold   int64
	Concurrency int
}

func New(subs SubscriberSource, writer FeedWriter, opts Options) *Fanner {
	if opts.Threshold <= 0 {
		opts.Threshold = DefaultThreshold
	}
	if opts.Concurrency <= 0 {
		opts.Concurrency = 8
	}
	return &Fanner{subs: subs, writer: writer, threshold: opts.Threshold, concurrency: opts.Concurrency}
}

// Result reports what the fan-out did, which is what the caller logs and what
// the FanOut RPC returns.
type Result struct {
	SubscribersWritten int64
	UsedReadFanout     bool
}

// FanOut materialises a new upload into subscriber feeds.
//
// It is safe to call more than once for the same video: feed rows are keyed by
// (user_id, published_at, video_id), so a replay overwrites rather than
// duplicating.
func (f *Fanner) FanOut(ctx context.Context, channelID string, item Item) (Result, error) {
	l := log.FromContext(ctx).With(
		slog.String("channel_id", channelID),
		slog.String("video_id", item.VideoID),
	)

	count, err := f.subs.CountSubscribers(ctx, channelID)
	if err != nil {
		return Result{}, fmt.Errorf("count subscribers: %w", err)
	}

	if count >= f.threshold {
		// Writing 10 million rows would take minutes and monopolise the
		// datastore. The channel's uploads are merged in at query time instead.
		if err := f.writer.MarkCelebrityUpload(ctx, channelID, item); err != nil {
			return Result{}, fmt.Errorf("mark celebrity upload: %w", err)
		}
		l.Info("used read-time fan-out", slog.Int64("subscribers", count))
		return Result{UsedReadFanout: true}, nil
	}

	written, err := f.writeFanout(ctx, channelID, item)
	if err != nil {
		return Result{SubscribersWritten: written}, err
	}
	l.Info("used write-time fan-out", slog.Int64("subscribers_written", written))
	return Result{SubscribersWritten: written}, nil
}

func (f *Fanner) writeFanout(ctx context.Context, channelID string, item Item) (int64, error) {
	var (
		mu       sync.Mutex
		written  int64
		firstErr error
		wg       sync.WaitGroup
	)
	sem := make(chan struct{}, f.concurrency)

	// A child context so that the first hard failure cancels in-flight batches
	// instead of letting them continue against a datastore that is already
	// rejecting writes.
	batchCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	err := f.subs.EachSubscriberBatch(batchCtx, channelID, BatchSize, func(batch []string) error {
		if len(batch) == 0 {
			return nil
		}
		ids := append([]string(nil), batch...) // the source may reuse its slice

		select {
		case sem <- struct{}{}:
		case <-batchCtx.Done():
			return batchCtx.Err()
		}

		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { <-sem }()

			if err := f.writer.WriteBatch(batchCtx, ids, item); err != nil {
				mu.Lock()
				if firstErr == nil {
					firstErr = err
					cancel()
				}
				mu.Unlock()
				return
			}
			mu.Lock()
			written += int64(len(ids))
			mu.Unlock()
		}()
		return nil
	})

	wg.Wait()

	mu.Lock()
	defer mu.Unlock()
	if firstErr != nil {
		// Partial fan-out is reported honestly: some subscribers have the item
		// and some do not. A retry converges because writes are keyed.
		return written, fmt.Errorf("fan-out incomplete after %d subscribers: %w", written, firstErr)
	}
	if err != nil && !errors.Is(err, context.Canceled) {
		return written, fmt.Errorf("enumerate subscribers: %w", err)
	}
	return written, nil
}

// Strategy reports which path a channel would take, without doing the work.
// Used by the admin tooling and by tests.
func (f *Fanner) Strategy(ctx context.Context, channelID string) (string, int64, error) {
	count, err := f.subs.CountSubscribers(ctx, channelID)
	if err != nil {
		return "", 0, err
	}
	if count >= f.threshold {
		return "read", count, nil
	}
	return "write", count, nil
}

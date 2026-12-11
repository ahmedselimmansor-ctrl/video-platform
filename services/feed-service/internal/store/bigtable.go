package store

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"cloud.google.com/go/bigtable"
	"google.golang.org/api/option"

	"github.com/ahmedselimmansor-ctrl/video-platform/services/feed-service/internal/fanout"
)

// Tables and column families. Created by Terraform, never at runtime — a
// schema change is a reviewed deploy artefact, not a side effect of a service
// starting up.
const (
	TableUserFeed       = "user_feed"
	TableSubscriptions  = "subscriptions"
	TableChannelUploads = "channel_uploads"
	TableTrending       = "trending"

	familyFeed         = "f"
	familySubscription = "s"
	familyUpload       = "u"
	familyTrending     = "t"
)

// Bigtable implements Store.
//
// Every row key here exists to make one query a single forward range scan.
// Bigtable has no secondary index, so a key that does not match the query is a
// query that cannot be served.
type Bigtable struct {
	client *bigtable.Client
}

func NewBigtable(ctx context.Context, projectID, instanceID string, opts ...option.ClientOption) (*Bigtable, error) {
	client, err := bigtable.NewClient(ctx, projectID, instanceID, opts...)
	if err != nil {
		return nil, fmt.Errorf("open bigtable client: %w", err)
	}
	return &Bigtable{client: client}, nil
}

func (b *Bigtable) Close() error { return b.client.Close() }

// ---- row keys ----

// reverseTimestamp returns MaxInt64 - millis, zero-padded to 19 digits.
//
// Bigtable scans ascending and orders keys lexicographically. The complement
// makes "newest first" a plain forward scan; the padding is what keeps that
// ordering correct, because without it "9..." sorts before "10...".
func reverseTimestamp(t time.Time) string {
	ms := t.UTC().UnixMilli()
	if ms < 0 {
		ms = 0
	}
	return fmt.Sprintf("%019d", math.MaxInt64-ms)
}

func timeFromReverse(padded string) (time.Time, bool) {
	rev, err := strconv.ParseInt(padded, 10, 64)
	if err != nil {
		return time.Time{}, false
	}
	return time.UnixMilli(math.MaxInt64 - rev).UTC(), true
}

func feedRowKey(userID string, at time.Time, videoID string) string {
	return userID + "#" + reverseTimestamp(at) + "#" + videoID
}

func channelUploadRowKey(channelID string, at time.Time, videoID string) string {
	return channelID + "#" + reverseTimestamp(at) + "#" + videoID
}

// Subscriptions are stored twice, under two prefixes.
//
// "sub#" answers "what does this user follow" and "chan#" answers "who follows
// this channel". Both questions are on the hot path — the first on every feed
// read, the second on every fan-out — and one row key cannot serve both.
func subscriptionRowKey(subscriberID, channelID string) string {
	return "sub#" + subscriberID + "#" + channelID
}

func subscriberRowKey(channelID, subscriberID string) string {
	return "chan#" + channelID + "#" + subscriberID
}

// prefixEnd returns the exclusive upper bound of a prefix range.
func prefixEnd(prefix string) string {
	b := []byte(prefix)
	for i := len(b) - 1; i >= 0; i-- {
		if b[i] < 0xff {
			b[i]++
			return string(b[:i+1])
		}
	}
	return ""
}

// ---- subscriptions ----

func (b *Bigtable) Subscribe(ctx context.Context, subscriberID, channelID, notify string) (int64, error) {
	tbl := b.client.Open(TableSubscriptions)
	ts := bigtable.Now()

	forward := bigtable.NewMutation()
	forward.Set(familySubscription, "channel_id", ts, []byte(channelID))
	forward.Set(familySubscription, "notify", ts, []byte(notify))

	reverse := bigtable.NewMutation()
	reverse.Set(familySubscription, "subscriber_id", ts, []byte(subscriberID))
	reverse.Set(familySubscription, "notify", ts, []byte(notify))

	// ApplyBulk rather than two Applys: both rows are the same logical fact,
	// and writing one without the other leaves the graph inconsistent in a way
	// nothing else repairs.
	keys := []string{
		subscriptionRowKey(subscriberID, channelID),
		subscriberRowKey(channelID, subscriberID),
	}
	errs, err := tbl.ApplyBulk(ctx, keys, []*bigtable.Mutation{forward, reverse})
	if err != nil {
		return 0, fmt.Errorf("write subscription: %w", err)
	}
	for _, e := range errs {
		if e != nil {
			return 0, fmt.Errorf("write subscription row: %w", e)
		}
	}

	return b.CountSubscribers(ctx, channelID)
}

func (b *Bigtable) Unsubscribe(ctx context.Context, subscriberID, channelID string) (int64, error) {
	tbl := b.client.Open(TableSubscriptions)

	drop := bigtable.NewMutation()
	drop.DeleteRow()
	dropReverse := bigtable.NewMutation()
	dropReverse.DeleteRow()

	keys := []string{
		subscriptionRowKey(subscriberID, channelID),
		subscriberRowKey(channelID, subscriberID),
	}
	errs, err := tbl.ApplyBulk(ctx, keys, []*bigtable.Mutation{drop, dropReverse})
	if err != nil {
		return 0, fmt.Errorf("delete subscription: %w", err)
	}
	for _, e := range errs {
		if e != nil {
			return 0, fmt.Errorf("delete subscription row: %w", e)
		}
	}

	return b.CountSubscribers(ctx, channelID)
}

func (b *Bigtable) ListSubscriptions(ctx context.Context, subscriberID string) ([]string, error) {
	tbl := b.client.Open(TableSubscriptions)
	prefix := "sub#" + subscriberID + "#"

	var out []string
	err := tbl.ReadRows(ctx, bigtable.PrefixRange(prefix), func(row bigtable.Row) bool {
		out = append(out, strings.TrimPrefix(row.Key(), prefix))
		return true
	}, bigtable.RowFilter(bigtable.ChainFilters(
		bigtable.FamilyFilter(familySubscription),
		bigtable.LatestNFilter(1),
		// The key already carries the channel ID, so the cell values are dead
		// weight on a scan that may return thousands of rows.
		bigtable.StripValueFilter(),
	)))
	if err != nil {
		return nil, fmt.Errorf("list subscriptions: %w", err)
	}
	return out, nil
}

// CountSubscribers scans the reverse index.
//
// Bigtable has no COUNT, so this is a key-only scan. It is why the fan-out
// threshold exists at all: past a certain size you stop asking this question
// per upload and switch to read-time merge.
func (b *Bigtable) CountSubscribers(ctx context.Context, channelID string) (int64, error) {
	tbl := b.client.Open(TableSubscriptions)
	prefix := "chan#" + channelID + "#"

	var count int64
	err := tbl.ReadRows(ctx, bigtable.PrefixRange(prefix), func(bigtable.Row) bool {
		count++
		return true
	}, bigtable.RowFilter(bigtable.ChainFilters(
		bigtable.CellsPerRowLimitFilter(1),
		bigtable.StripValueFilter(),
	)))
	if err != nil {
		return 0, fmt.Errorf("count subscribers: %w", err)
	}
	return count, nil
}

// EachSubscriberBatch streams the reverse index in batches.
//
// Streaming rather than returning a slice is the point: a channel with ten
// million subscribers must not materialise ten million IDs in one pod's heap.
func (b *Bigtable) EachSubscriberBatch(ctx context.Context, channelID string, batchSize int, fn func([]string) error) error {
	if batchSize <= 0 {
		batchSize = fanout.BatchSize
	}

	tbl := b.client.Open(TableSubscriptions)
	prefix := "chan#" + channelID + "#"

	batch := make([]string, 0, batchSize)
	var callbackErr error

	err := tbl.ReadRows(ctx, bigtable.PrefixRange(prefix), func(row bigtable.Row) bool {
		batch = append(batch, strings.TrimPrefix(row.Key(), prefix))
		if len(batch) < batchSize {
			return true
		}
		if callbackErr = fn(batch); callbackErr != nil {
			return false
		}
		batch = batch[:0]
		return true
	}, bigtable.RowFilter(bigtable.ChainFilters(
		bigtable.CellsPerRowLimitFilter(1),
		bigtable.StripValueFilter(),
	)))

	if callbackErr != nil {
		return callbackErr
	}
	if err != nil {
		return fmt.Errorf("scan subscribers: %w", err)
	}
	if len(batch) > 0 {
		return fn(batch)
	}
	return nil
}

// ---- feed writes ----

func (b *Bigtable) WriteBatch(ctx context.Context, userIDs []string, item fanout.Item) error {
	tbl := b.client.Open(TableUserFeed)
	ts := bigtable.Now()

	keys := make([]string, 0, len(userIDs))
	muts := make([]*bigtable.Mutation, 0, len(userIDs))

	for _, userID := range userIDs {
		mut := bigtable.NewMutation()
		// Denormalised: a feed card renders without a metadata round-trip. The
		// cost is a stale title if a creator renames a video, which is a far
		// better trade than 20 lookups per feed page.
		mut.Set(familyFeed, "owner_id", ts, []byte(item.OwnerID))
		mut.Set(familyFeed, "title", ts, []byte(item.Title))
		mut.Set(familyFeed, "thumbnail", ts, []byte(item.ThumbnailURL))
		mut.Set(familyFeed, "duration_ms", ts, encodeInt64(item.DurationMS))
		mut.Set(familyFeed, "view_count", ts, encodeInt64(item.ViewCount))
		mut.Set(familyFeed, "reason", ts, []byte(item.Reason))

		keys = append(keys, feedRowKey(userID, item.PublishedAt, item.VideoID))
		muts = append(muts, mut)
	}

	errs, err := tbl.ApplyBulk(ctx, keys, muts)
	if err != nil {
		return fmt.Errorf("write feed batch: %w", err)
	}
	// ApplyBulk reports per-row failures rather than failing the call, so a
	// partial write is silent unless it is checked.
	for i, e := range errs {
		if e != nil {
			return fmt.Errorf("write feed row %s: %w", keys[i], e)
		}
	}
	return nil
}

func (b *Bigtable) MarkCelebrityUpload(ctx context.Context, channelID string, item fanout.Item) error {
	tbl := b.client.Open(TableChannelUploads)
	ts := bigtable.Now()

	mut := bigtable.NewMutation()
	mut.Set(familyUpload, "owner_id", ts, []byte(item.OwnerID))
	mut.Set(familyUpload, "title", ts, []byte(item.Title))
	mut.Set(familyUpload, "thumbnail", ts, []byte(item.ThumbnailURL))
	mut.Set(familyUpload, "duration_ms", ts, encodeInt64(item.DurationMS))
	mut.Set(familyUpload, "view_count", ts, encodeInt64(item.ViewCount))

	key := channelUploadRowKey(channelID, item.PublishedAt, item.VideoID)
	if err := tbl.Apply(ctx, key, mut); err != nil {
		return fmt.Errorf("mark celebrity upload: %w", err)
	}
	return nil
}

// ---- feed reads ----

// ReadFeed scans forward from the user prefix. Because the key embeds a
// reverse timestamp, forward order *is* newest-first — no sort, no filter.
func (b *Bigtable) ReadFeed(ctx context.Context, userID string, limit int, cursor string) ([]fanout.Item, string, error) {
	tbl := b.client.Open(TableUserFeed)
	prefix := userID + "#"

	rowRange := bigtable.PrefixRange(prefix)
	if cursor != "" {
		if !strings.HasPrefix(cursor, prefix) {
			// A cursor from someone else's feed would leak their rows.
			return nil, "", errors.New("cursor does not belong to this user")
		}
		rowRange = bigtable.NewRange(cursor+"\x00", prefixEnd(prefix))
	}

	var (
		items []fanout.Item
		keys  []string
	)
	// One extra row tells us whether another page exists, without a count.
	err := tbl.ReadRows(ctx, rowRange, func(row bigtable.Row) bool {
		item, ok := itemFromRow(row, familyFeed)
		if ok {
			items = append(items, item)
			keys = append(keys, row.Key())
		}
		return len(items) <= limit
	}, bigtable.RowFilter(bigtable.LatestNFilter(1)), bigtable.LimitRows(int64(limit+1)))
	if err != nil {
		return nil, "", fmt.Errorf("read feed: %w", err)
	}

	next := ""
	if len(items) > limit {
		items = items[:limit]
		next = keys[limit-1]
	}
	return items, next, nil
}

func (b *Bigtable) ReadCelebrityUploads(ctx context.Context, channelIDs []string, since time.Time, limit int) ([]fanout.Item, error) {
	if len(channelIDs) == 0 {
		return nil, nil
	}

	tbl := b.client.Open(TableChannelUploads)

	// One RowRangeList instead of N sequential reads: a home feed merges every
	// large channel the viewer follows, and doing that serially would blow the
	// latency budget on its own.
	//
	// The range is bounded by `since` at the *low* end of the key space,
	// because a reverse timestamp inverts the comparison: newer means smaller.
	ranges := make(bigtable.RowRangeList, 0, len(channelIDs))
	for _, channelID := range channelIDs {
		start := channelID + "#"
		end := channelID + "#" + reverseTimestamp(since)
		ranges = append(ranges, bigtable.NewRange(start, end))
	}

	var items []fanout.Item
	err := tbl.ReadRows(ctx, ranges, func(row bigtable.Row) bool {
		if item, ok := itemFromRow(row, familyUpload); ok {
			item.Reason = "subscription"
			items = append(items, item)
		}
		return len(items) < limit
	}, bigtable.RowFilter(bigtable.LatestNFilter(1)))
	if err != nil {
		return nil, fmt.Errorf("read channel uploads: %w", err)
	}
	return items, nil
}

// ---- trending ----

func (b *Bigtable) ReadTrending(ctx context.Context, country string, limit int, cursor string) ([]fanout.Item, string, error) {
	tbl := b.client.Open(TableTrending)
	prefix := country + "#"

	rowRange := bigtable.PrefixRange(prefix)
	if cursor != "" {
		if !strings.HasPrefix(cursor, prefix) {
			return nil, "", errors.New("cursor does not belong to this country")
		}
		rowRange = bigtable.NewRange(cursor+"\x00", prefixEnd(prefix))
	}

	var (
		items []fanout.Item
		keys  []string
	)
	err := tbl.ReadRows(ctx, rowRange, func(row bigtable.Row) bool {
		item, ok := itemFromRow(row, familyTrending)
		if ok {
			item.Reason = "trending"
			items = append(items, item)
			keys = append(keys, row.Key())
		}
		return len(items) <= limit
	}, bigtable.RowFilter(bigtable.LatestNFilter(1)), bigtable.LimitRows(int64(limit+1)))
	if err != nil {
		return nil, "", fmt.Errorf("read trending: %w", err)
	}

	next := ""
	if len(items) > limit {
		items = items[:limit]
		next = keys[limit-1]
	}
	return items, next, nil
}

// RecordTrending replaces a country's list.
//
// The rank is baked into the row key, so a forward scan returns the ranking
// without a sort. Rewriting the whole list rather than merging is deliberate:
// trending is a ranked snapshot, and merging two snapshots produces an order
// that reflects neither.
func (b *Bigtable) RecordTrending(ctx context.Context, country string, items []fanout.Item) error {
	tbl := b.client.Open(TableTrending)
	ts := bigtable.Now()

	keys := make([]string, 0, len(items))
	muts := make([]*bigtable.Mutation, 0, len(items))

	for rank, item := range items {
		mut := bigtable.NewMutation()
		mut.Set(familyTrending, "owner_id", ts, []byte(item.OwnerID))
		mut.Set(familyTrending, "title", ts, []byte(item.Title))
		mut.Set(familyTrending, "thumbnail", ts, []byte(item.ThumbnailURL))
		mut.Set(familyTrending, "duration_ms", ts, encodeInt64(item.DurationMS))
		mut.Set(familyTrending, "view_count", ts, encodeInt64(item.ViewCount))
		mut.Set(familyTrending, "video_id", ts, []byte(item.VideoID))

		keys = append(keys, fmt.Sprintf("%s#%04d", country, rank))
		muts = append(muts, mut)
	}

	errs, err := tbl.ApplyBulk(ctx, keys, muts)
	if err != nil {
		return fmt.Errorf("write trending: %w", err)
	}
	for i, e := range errs {
		if e != nil {
			return fmt.Errorf("write trending row %s: %w", keys[i], e)
		}
	}
	return nil
}

// PreferredCategories is not served from Bigtable.
//
// Category affinity is a modelling question, and the recommendation service
// owns it with the analytics data to answer it properly. Returning nothing here
// costs ranking relevance, not the feed — so it degrades rather than fails.
func (b *Bigtable) PreferredCategories(context.Context, string) ([]string, error) {
	return nil, nil
}

// ---- row decoding ----

func itemFromRow(row bigtable.Row, family string) (fanout.Item, bool) {
	item := fanout.Item{}

	// The key carries the identity and the timestamp: {prefix}#{reverse_ts}#{video_id}.
	parts := strings.Split(row.Key(), "#")
	if len(parts) < 3 {
		return item, false
	}
	item.VideoID = parts[len(parts)-1]
	if at, ok := timeFromReverse(parts[len(parts)-2]); ok {
		item.PublishedAt = at
	}

	for _, cell := range row[family] {
		_, column, _ := strings.Cut(cell.Column, ":")
		switch column {
		case "owner_id":
			item.OwnerID = string(cell.Value)
		case "title":
			item.Title = string(cell.Value)
		case "thumbnail":
			item.ThumbnailURL = string(cell.Value)
		case "duration_ms":
			item.DurationMS = decodeInt64(cell.Value)
		case "view_count":
			item.ViewCount = decodeInt64(cell.Value)
		case "reason":
			item.Reason = string(cell.Value)
		case "video_id":
			// Trending rows key on rank, so the video ID lives in a column.
			item.VideoID = string(cell.Value)
		}
	}

	return item, item.VideoID != ""
}

func encodeInt64(v int64) []byte {
	b := make([]byte, 8)
	binary.BigEndian.PutUint64(b, uint64(v))
	return b
}

func decodeInt64(b []byte) int64 {
	if len(b) != 8 {
		return 0
	}
	return int64(binary.BigEndian.Uint64(b))
}

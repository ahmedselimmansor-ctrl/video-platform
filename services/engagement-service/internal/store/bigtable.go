package store

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"cloud.google.com/go/bigtable"
	"google.golang.org/api/option"

	"github.com/ahmedselimmansor-ctrl/video-platform/services/engagement-service/internal/domain"
)

// Table and column-family names. Families are created by Terraform, not at
// runtime — schema changes are a deploy artefact, not a side effect of a
// service starting up.
const (
	TableCounters = "video_counters"
	TableHistory  = "watch_history"
	TableProgress = "watch_progress"
	TableViewsTS  = "video_views_ts"
	TableDedup    = "event_dedup"

	familyCounter   = "c"
	familyWatch     = "w"
	familyViews     = "v"
	familyDedup     = "d"
	columnTotal     = "total"
	columnEventSeen = "seen"
)

// Bigtable implements Store.
//
// Counter writes use ReadModifyWrite, which is atomic per row on the server.
// That is why the counters table must use single-cluster routing: Bigtable
// replication is last-write-wins per cell, so replicated increments silently
// drop concurrent updates. See docs/02-data-model.md#replication.
type Bigtable struct {
	client *bigtable.Client
	admin  bool
}

// NewBigtable opens a client. When BIGTABLE_EMULATOR_HOST is set the library
// routes to the local emulator automatically, which is how `make dev` runs
// against the same code path as production.
func NewBigtable(ctx context.Context, projectID, instanceID string, opts ...option.ClientOption) (*Bigtable, error) {
	client, err := bigtable.NewClient(ctx, projectID, instanceID, opts...)
	if err != nil {
		return nil, fmt.Errorf("open bigtable client: %w", err)
	}
	return &Bigtable{client: client}, nil
}

func (b *Bigtable) Close() error { return b.client.Close() }

func (b *Bigtable) IncrementCounter(ctx context.Context, videoID, metric string, delta int64, at time.Time) error {
	tbl := b.client.Open(TableCounters)

	rmw := bigtable.NewReadModifyWrite()
	rmw.Increment(familyCounter, columnTotal, delta)
	// The daily bucket lets the creator dashboard chart a day range without
	// scanning the raw event stream.
	rmw.Increment(familyCounter, domain.DailyColumn(at), delta)

	if _, err := tbl.ApplyReadModifyWrite(ctx, domain.CounterRowKey(videoID, metric), rmw); err != nil {
		return fmt.Errorf("increment %s for %s: %w", metric, videoID, err)
	}
	return nil
}

func (b *Bigtable) GetCounters(ctx context.Context, videoID string) (*domain.Counters, error) {
	tbl := b.client.Open(TableCounters)
	out := &domain.Counters{VideoID: videoID, AsOf: time.Now().UTC()}

	err := tbl.ReadRows(ctx,
		bigtable.PrefixRange(domain.CounterRowPrefix(videoID)),
		func(row bigtable.Row) bool {
			applyCounterRow(out, row)
			return true
		},
		// Only the running total is needed here; the daily columns would
		// multiply the response size for no benefit on the watch path.
		bigtable.RowFilter(bigtable.ChainFilters(
			bigtable.FamilyFilter(familyCounter),
			bigtable.ColumnFilter(columnTotal),
			bigtable.LatestNFilter(1),
		)),
	)
	if err != nil {
		return nil, fmt.Errorf("read counters for %s: %w", videoID, err)
	}
	return out, nil
}

func (b *Bigtable) BatchGetCounters(ctx context.Context, videoIDs []string) (map[string]*domain.Counters, error) {
	if len(videoIDs) == 0 {
		return map[string]*domain.Counters{}, nil
	}
	tbl := b.client.Open(TableCounters)

	// One RowRangeList request rather than N round trips: a feed page needs 20
	// videos' counters, and 20 sequential reads would blow the latency budget.
	ranges := make(bigtable.RowRangeList, 0, len(videoIDs))
	for _, id := range videoIDs {
		ranges = append(ranges, bigtable.PrefixRange(domain.CounterRowPrefix(id)))
	}

	now := time.Now().UTC()
	out := make(map[string]*domain.Counters, len(videoIDs))
	for _, id := range videoIDs {
		out[id] = &domain.Counters{VideoID: id, AsOf: now}
	}

	err := tbl.ReadRows(ctx, ranges, func(row bigtable.Row) bool {
		videoID, _, ok := splitCounterKey(row.Key())
		if !ok {
			return true
		}
		if c, exists := out[videoID]; exists {
			applyCounterRow(c, row)
		}
		return true
	}, bigtable.RowFilter(bigtable.ChainFilters(
		bigtable.FamilyFilter(familyCounter),
		bigtable.ColumnFilter(columnTotal),
		bigtable.LatestNFilter(1),
	)))
	if err != nil {
		return nil, fmt.Errorf("batch read counters: %w", err)
	}
	return out, nil
}

func (b *Bigtable) GetReaction(ctx context.Context, userID, videoID string) (domain.Reaction, error) {
	tbl := b.client.Open(TableHistory)

	row, err := tbl.ReadRow(ctx, "reaction#"+domain.ReactionRowKey(userID, videoID),
		bigtable.RowFilter(bigtable.LatestNFilter(1)))
	if err != nil {
		return domain.ReactionNone, fmt.Errorf("read reaction: %w", err)
	}
	for _, item := range row[familyWatch] {
		if strings.HasSuffix(item.Column, ":reaction") {
			return domain.Reaction(item.Value), nil
		}
	}
	return domain.ReactionNone, nil
}

func (b *Bigtable) SetReaction(ctx context.Context, userID, videoID string, r domain.Reaction) (domain.Reaction, error) {
	previous, err := b.GetReaction(ctx, userID, videoID)
	if err != nil {
		return domain.ReactionNone, err
	}
	if previous == r {
		return previous, nil // idempotent: nothing to write
	}

	tbl := b.client.Open(TableHistory)
	mut := bigtable.NewMutation()
	// A single cell holding the current reaction, not an append-only log:
	// membership is the truth, and re-applying it converges.
	mut.Set(familyWatch, "reaction", bigtable.Now(), []byte(r))
	if err := tbl.Apply(ctx, "reaction#"+domain.ReactionRowKey(userID, videoID), mut); err != nil {
		return domain.ReactionNone, fmt.Errorf("write reaction: %w", err)
	}
	return previous, nil
}

func (b *Bigtable) SaveProgress(ctx context.Context, p *domain.WatchProgress) error {
	tbl := b.client.Open(TableProgress)
	ts := bigtable.Now()

	mut := bigtable.NewMutation()
	mut.Set(familyWatch, "video_id", ts, []byte(p.VideoID))
	mut.Set(familyWatch, "position_ms", ts, encodeInt64(p.PositionMS))
	mut.Set(familyWatch, "duration_ms", ts, encodeInt64(p.DurationMS))
	mut.Set(familyWatch, "completed", ts, []byte(strconv.FormatBool(p.Completed)))

	if err := tbl.Apply(ctx, domain.ProgressRowKey(p.UserID, p.VideoID), mut); err != nil {
		return fmt.Errorf("save watch progress: %w", err)
	}
	return nil
}

func (b *Bigtable) GetProgress(ctx context.Context, userID, videoID string) (*domain.WatchProgress, error) {
	tbl := b.client.Open(TableProgress)

	row, err := tbl.ReadRow(ctx, domain.ProgressRowKey(userID, videoID),
		bigtable.RowFilter(bigtable.LatestNFilter(1)))
	if err != nil {
		return nil, fmt.Errorf("read watch progress: %w", err)
	}
	if len(row) == 0 {
		return nil, domain.ErrNotFound
	}

	p := &domain.WatchProgress{UserID: userID, VideoID: videoID}
	applyProgressRow(p, row)
	return p, nil
}

// AppendHistory writes the time-ordered history row. It is separate from
// SaveProgress because the two answer different questions: "where was I in this
// video" is a point lookup, "what have I watched" is a range scan.
func (b *Bigtable) AppendHistory(ctx context.Context, p *domain.WatchProgress) error {
	tbl := b.client.Open(TableHistory)
	ts := bigtable.Now()

	mut := bigtable.NewMutation()
	mut.Set(familyWatch, "video_id", ts, []byte(p.VideoID))
	mut.Set(familyWatch, "position_ms", ts, encodeInt64(p.PositionMS))
	mut.Set(familyWatch, "duration_ms", ts, encodeInt64(p.DurationMS))
	mut.Set(familyWatch, "completed", ts, []byte(strconv.FormatBool(p.Completed)))

	key := domain.WatchHistoryRowKey(p.UserID, p.UpdatedAt)
	if err := tbl.Apply(ctx, key, mut); err != nil {
		return fmt.Errorf("append watch history: %w", err)
	}
	return nil
}

// ListHistory scans forward from the user prefix. Because the key embeds a
// reverse timestamp, forward order *is* newest-first — no sorting required.
//
// The cursor is the last row key seen, so paging resumes exactly where it
// stopped even if new rows were written in between.
func (b *Bigtable) ListHistory(ctx context.Context, userID string, limit int, cursor string) ([]*domain.WatchProgress, string, error) {
	if limit <= 0 || limit > 100 {
		limit = 20
	}
	tbl := b.client.Open(TableHistory)

	prefix := domain.WatchHistoryPrefix(userID)
	rowRange := bigtable.PrefixRange(prefix)
	if cursor != "" {
		if !strings.HasPrefix(cursor, prefix) {
			return nil, "", errors.New("cursor does not belong to this user")
		}
		// Open-ended at the top so the scan stays within the user's prefix.
		rowRange = bigtable.NewRange(cursor+"\x00", prefixEnd(prefix))
	}

	var (
		out  []*domain.WatchProgress
		keys []string
	)
	// Read one extra row to learn whether another page exists without paying
	// for a second query.
	err := tbl.ReadRows(ctx, rowRange, func(row bigtable.Row) bool {
		p := &domain.WatchProgress{UserID: userID}
		applyProgressRow(p, row)
		if ts, ok := timestampFromHistoryKey(row.Key()); ok {
			p.UpdatedAt = ts
		}
		out = append(out, p)
		keys = append(keys, row.Key())
		return len(out) <= limit
	}, bigtable.RowFilter(bigtable.LatestNFilter(1)), bigtable.LimitRows(int64(limit+1)))
	if err != nil {
		return nil, "", fmt.Errorf("scan watch history: %w", err)
	}

	next := ""
	if len(out) > limit {
		out = out[:limit]
		// The cursor is the last row key actually returned, so the next page
		// resumes exactly here even if rows were written in between.
		next = keys[limit-1]
	}
	return out, next, nil
}

func (b *Bigtable) RecordViewSample(ctx context.Context, ev domain.ViewEvent) error {
	tbl := b.client.Open(TableViewsTS)

	rmw := bigtable.NewReadModifyWrite()
	rmw.Increment(familyViews, "count", 1)
	rmw.Increment(familyViews, "watch_ms", ev.WatchMS)
	if ev.BufferingMS > 0 {
		rmw.Increment(familyViews, "buffering_ms", ev.BufferingMS)
	}

	key := domain.ViewTimeSeriesRowKey(ev.VideoID, ev.OccurredAt)
	if _, err := tbl.ApplyReadModifyWrite(ctx, key, rmw); err != nil {
		return fmt.Errorf("record view sample: %w", err)
	}
	return nil
}

// SeenEvent uses a conditional mutation so the check and the claim are one
// atomic operation. A read followed by a write would let two concurrent
// deliveries of the same event both conclude "not seen".
func (b *Bigtable) SeenEvent(ctx context.Context, eventID string, _ time.Duration) (bool, error) {
	tbl := b.client.Open(TableDedup)

	mut := bigtable.NewMutation()
	mut.Set(familyDedup, columnEventSeen, bigtable.Now(), []byte{1})

	cond := bigtable.NewCondMutation(
		bigtable.ChainFilters(bigtable.FamilyFilter(familyDedup), bigtable.LatestNFilter(1)),
		nil, // row exists -> write nothing
		mut, // row absent  -> claim it
	)

	var existed bool
	if err := tbl.Apply(ctx, eventID, cond, bigtable.GetCondMutationResult(&existed)); err != nil {
		return false, fmt.Errorf("dedup check: %w", err)
	}
	// TTL is enforced by the table's garbage-collection policy (maxage), set in
	// Terraform, rather than by a per-write expiry.
	return existed, nil
}

// ---- helpers ----

func applyCounterRow(c *domain.Counters, row bigtable.Row) {
	_, metric, ok := splitCounterKey(row.Key())
	if !ok {
		return
	}
	for _, item := range row[familyCounter] {
		if !strings.HasSuffix(item.Column, ":"+columnTotal) {
			continue
		}
		v := decodeInt64(item.Value)
		switch metric {
		case domain.MetricViews:
			c.ViewCount = v
		case domain.MetricLikes:
			c.LikeCount = v
		case domain.MetricDislikes:
			c.DislikeCount = v
		case domain.MetricComments:
			c.CommentCount = v
		}
	}
}

func applyProgressRow(p *domain.WatchProgress, row bigtable.Row) {
	for _, item := range row[familyWatch] {
		_, col, _ := strings.Cut(item.Column, ":")
		switch col {
		case "video_id":
			p.VideoID = string(item.Value)
		case "position_ms":
			p.PositionMS = decodeInt64(item.Value)
		case "duration_ms":
			p.DurationMS = decodeInt64(item.Value)
		case "completed":
			p.Completed = string(item.Value) == "true"
		}
		if item.Timestamp > 0 {
			p.UpdatedAt = item.Timestamp.Time().UTC()
		}
	}
}

// splitCounterKey inverts CounterRowKey: {reverse(video_id)}#{metric}.
func splitCounterKey(key string) (videoID, metric string, ok bool) {
	reversed, metric, found := strings.Cut(key, "#")
	if !found {
		return "", "", false
	}
	return domain.ReverseString(reversed), metric, true
}

func timestampFromHistoryKey(key string) (time.Time, bool) {
	_, suffix, found := strings.Cut(key, "#")
	if !found {
		return time.Time{}, false
	}
	rev, err := strconv.ParseInt(suffix, 10, 64)
	if err != nil {
		return time.Time{}, false
	}
	return domain.TimeFromReverse(rev), true
}

// Bigtable stores counters as 8-byte big-endian integers; ReadModifyWrite
// increments assume exactly this encoding.
func encodeInt64(v int64) []byte {
	b := make([]byte, 8)
	binary.BigEndian.PutUint64(b, uint64(v))
	return b
}

func decodeInt64(b []byte) int64 {
	if len(b) != 8 {
		// Tolerate a short or malformed cell rather than panicking on the read
		// path: a bad cell should degrade one counter, not the whole request.
		if n, err := strconv.ParseInt(string(b), 10, 64); err == nil {
			return n
		}
		return 0
	}
	return int64(binary.BigEndian.Uint64(b))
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
	return "" // unbounded
}

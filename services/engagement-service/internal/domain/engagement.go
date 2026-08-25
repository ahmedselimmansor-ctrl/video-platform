// Package domain holds engagement-service entities and the key-design rules
// that make Bigtable behave.
//
// Bigtable has no secondary index: the row key *is* the query plan. Every
// helper here exists to keep writes spread across tablets and reads expressible
// as a single forward range scan.
package domain

import (
	"errors"
	"fmt"
	"hash/fnv"
	"math"
	"strings"
	"time"
)

type Reaction string

const (
	ReactionNone    Reaction = "none"
	ReactionLike    Reaction = "like"
	ReactionDislike Reaction = "dislike"
)

func ParseReaction(s string) (Reaction, error) {
	switch Reaction(strings.ToLower(strings.TrimSpace(s))) {
	case ReactionNone:
		return ReactionNone, nil
	case ReactionLike:
		return ReactionLike, nil
	case ReactionDislike:
		return ReactionDislike, nil
	default:
		return "", fmt.Errorf("%w: %q", ErrInvalidReaction, s)
	}
}

type Counters struct {
	VideoID      string
	ViewCount    int64
	LikeCount    int64
	DislikeCount int64
	CommentCount int64
	AsOf         time.Time
}

type WatchProgress struct {
	VideoID    string
	UserID     string
	PositionMS int64
	DurationMS int64
	Completed  bool
	UpdatedAt  time.Time
}

// ViewEvent is one playback beacon. EventID is client-generated and is the
// deduplication key: Pub/Sub is at-least-once, so without it a redelivery
// double-counts.
type ViewEvent struct {
	EventID     string
	VideoID     string
	UserID      string
	SessionID   string
	WatchMS     int64
	PositionMS  int64
	Rendition   string
	BufferingMS int64
	StartupMS   int64
	DeviceType  string
	Country     string
	Referrer    string
	OccurredAt  time.Time
}

var (
	ErrInvalidReaction = errors.New("invalid reaction")
	ErrMissingVideoID  = errors.New("video_id is required")
	ErrMissingEventID  = errors.New("event_id is required")
	ErrNotFound        = errors.New("not found")
)

// MinWatchMSForView is how much playback counts as a view. Anything shorter is
// a scrub, a preload, or a bot, and counting it inflates every metric that
// matters downstream.
const MinWatchMSForView int64 = 3000

// CompletionThreshold is the fraction of a video watched before it counts as
// finished. 90% rather than 100% because credits and outros are routinely
// skipped, and requiring the last frame would under-report completion badly.
const CompletionThreshold = 0.90

func (v ViewEvent) Validate() error {
	if v.VideoID == "" {
		return ErrMissingVideoID
	}
	if v.EventID == "" {
		return ErrMissingEventID
	}
	return nil
}

// CountsAsView reports whether the beacon should increment the view counter.
func (v ViewEvent) CountsAsView() bool {
	return v.WatchMS >= MinWatchMSForView
}

func IsCompleted(positionMS, durationMS int64) bool {
	if durationMS <= 0 {
		return false
	}
	return float64(positionMS)/float64(durationMS) >= CompletionThreshold
}

// ---- Bigtable key construction ----

// ReverseString reverses a string so that sequentially-allocated or
// prefix-similar IDs land in different key ranges.
//
// Without this, a batch of videos created in the same second shares a key
// prefix and every one of their counter writes hits the same tablet. See
// docs/02-data-model.md#bigtable.
func ReverseString(s string) string {
	r := []rune(s)
	for i, j := 0, len(r)-1; i < j; i, j = i+1, j-1 {
		r[i], r[j] = r[j], r[i]
	}
	return string(r)
}

// CounterRowKey builds the video_counters row key: {reverse(video_id)}#{metric}.
func CounterRowKey(videoID, metric string) string {
	return ReverseString(videoID) + "#" + metric
}

// CounterRowPrefix matches every metric for one video, so all counters come
// back from a single prefix scan.
func CounterRowPrefix(videoID string) string {
	return ReverseString(videoID) + "#"
}

// ReverseTimestamp returns MaxInt64 - millis.
//
// Bigtable scans ascending. Storing the complement of the timestamp makes
// "newest first" a plain forward scan with a row limit — no sort, no reverse
// iteration, no filter.
func ReverseTimestamp(t time.Time) int64 {
	ms := t.UTC().UnixMilli()
	if ms < 0 {
		ms = 0
	}
	return math.MaxInt64 - ms
}

// TimeFromReverse inverts ReverseTimestamp.
func TimeFromReverse(rev int64) time.Time {
	return time.UnixMilli(math.MaxInt64 - rev).UTC()
}

// WatchHistoryRowKey builds {user_id}#{reverse_ts}, so a user's history is one
// forward range scan from "{user_id}#".
//
// The timestamp is zero-padded to 19 digits because Bigtable orders keys
// lexicographically: without padding, "9..." sorts before "10...", and the
// ordering the reverse timestamp was supposed to provide silently breaks.
func WatchHistoryRowKey(userID string, at time.Time) string {
	return fmt.Sprintf("%s#%019d", userID, ReverseTimestamp(at))
}

func WatchHistoryPrefix(userID string) string { return userID + "#" }

// ProgressRowKey stores the current position per (user, video). Unlike history,
// this is a point lookup, so it is keyed by identity rather than by time.
func ProgressRowKey(userID, videoID string) string {
	return userID + "#" + videoID
}

// ReactionRowKey stores set membership, not a counter.
//
// "user X likes video Y" is idempotent: applying it twice is the same as
// applying it once. A `+1` increment is not, which is why reactions are stored
// this way and the like count is derived rather than incremented per event.
func ReactionRowKey(userID, videoID string) string {
	return userID + "#" + videoID
}

// ViewShardCount spreads per-video time-series writes across tablets so a viral
// video does not concentrate every write on one tablet. 64 is chosen to stay
// well above the expected tablet count while keeping a fan-out read cheap.
const ViewShardCount = 64

// ShardFor returns a stable 2-digit shard prefix for a key.
func ShardFor(key string) string {
	h := fnv.New32a()
	_, _ = h.Write([]byte(key))
	return fmt.Sprintf("%02d", h.Sum32()%ViewShardCount)
}

// ViewTimeSeriesRowKey builds {shard}#{video_id}#{reverse_ts_minute} for the
// creator dashboard's per-minute series.
func ViewTimeSeriesRowKey(videoID string, at time.Time) string {
	minute := at.UTC().Truncate(time.Minute)
	return fmt.Sprintf("%s#%s#%019d", ShardFor(videoID), videoID, ReverseTimestamp(minute))
}

// Metric names, used as the row-key suffix and as column qualifiers.
const (
	MetricViews    = "views"
	MetricLikes    = "likes"
	MetricDislikes = "dislikes"
	MetricComments = "comments"
)

// DailyColumn is the column qualifier for a day bucket, which is what the
// creator dashboard's daily chart reads.
func DailyColumn(t time.Time) string {
	return t.UTC().Format("20060102")
}

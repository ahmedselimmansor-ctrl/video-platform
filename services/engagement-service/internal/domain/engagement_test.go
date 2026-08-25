package domain

import (
	"math"
	"sort"
	"strings"
	"testing"
	"time"
)

func TestReverseStringSpreadsSimilarPrefixes(t *testing.T) {
	// IDs allocated close together share a long prefix. Reversed, they differ
	// in the first character — which is what keeps them on different tablets.
	ids := []string{"video-0001", "video-0002", "video-0003"}
	firstBytes := map[byte]bool{}
	for _, id := range ids {
		firstBytes[ReverseString(id)[0]] = true
	}
	if len(firstBytes) != len(ids) {
		t.Fatalf("reversed keys should differ in their first byte, got %d distinct", len(firstBytes))
	}
}

func TestReverseStringIsAnInvolution(t *testing.T) {
	for _, s := range []string{"", "a", "abc", "9a2b-4f1c"} {
		if got := ReverseString(ReverseString(s)); got != s {
			t.Errorf("reversing twice should be identity: %q -> %q", s, got)
		}
	}
}

func TestReverseTimestampOrdersNewestFirst(t *testing.T) {
	older := time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)
	newer := time.Date(2026, 8, 24, 0, 0, 0, 0, time.UTC)

	// A newer event must produce a *smaller* reverse timestamp so an ascending
	// scan returns it first.
	if ReverseTimestamp(newer) >= ReverseTimestamp(older) {
		t.Fatal("newer timestamps must sort before older ones")
	}
}

func TestTimeFromReverseRoundTrips(t *testing.T) {
	original := time.Date(2026, 8, 24, 12, 34, 56, 0, time.UTC)
	if got := TimeFromReverse(ReverseTimestamp(original)); !got.Equal(original) {
		t.Fatalf("round trip: got %v, want %v", got, original)
	}
}

// This is the bug that zero-padding exists to prevent: Bigtable orders keys
// lexicographically, so an unpadded numeric suffix sorts wrong.
func TestWatchHistoryKeysSortLexicographicallyByRecency(t *testing.T) {
	base := time.Date(2026, 8, 24, 12, 0, 0, 0, time.UTC)
	times := []time.Time{
		base,
		base.Add(-time.Hour),
		base.Add(-24 * time.Hour),
		base.Add(-365 * 24 * time.Hour),
	}

	keys := make([]string, len(times))
	for i, ts := range times {
		keys[i] = WatchHistoryRowKey("user-1", ts)
	}

	sorted := append([]string(nil), keys...)
	sort.Strings(sorted)

	// keys is already newest-first; lexicographic sort must agree.
	for i := range keys {
		if keys[i] != sorted[i] {
			t.Fatalf("lexicographic order disagrees with recency at %d:\n got %v\nwant %v", i, sorted, keys)
		}
	}
}

func TestWatchHistoryKeyIsFixedWidth(t *testing.T) {
	base := time.Date(2026, 8, 24, 12, 0, 0, 0, time.UTC)
	k1 := WatchHistoryRowKey("u", base)
	k2 := WatchHistoryRowKey("u", base.Add(-100000*time.Hour))
	if len(k1) != len(k2) {
		t.Fatalf("timestamp suffix must be fixed width: %q vs %q", k1, k2)
	}
	if !strings.HasPrefix(k1, WatchHistoryPrefix("u")) {
		t.Fatalf("%q should start with the user prefix", k1)
	}
}

func TestReverseTimestampStaysPositive(t *testing.T) {
	// A zero or pre-epoch time must not produce a value that overflows the
	// 19-digit padding and corrupts key ordering.
	if got := ReverseTimestamp(time.Time{}); got != math.MaxInt64 {
		t.Fatalf("zero time: got %d, want %d", got, int64(math.MaxInt64))
	}
}

func TestCounterRowKeyAndPrefixAgree(t *testing.T) {
	key := CounterRowKey("video-1", MetricViews)
	prefix := CounterRowPrefix("video-1")
	if !strings.HasPrefix(key, prefix) {
		t.Fatalf("%q should start with %q", key, prefix)
	}
	// Every metric for one video must live under the same prefix so a single
	// scan returns them all.
	for _, m := range []string{MetricViews, MetricLikes, MetricDislikes, MetricComments} {
		if !strings.HasPrefix(CounterRowKey("video-1", m), prefix) {
			t.Errorf("metric %q escaped the prefix", m)
		}
	}
}

func TestShardForIsStableAndBounded(t *testing.T) {
	first := ShardFor("video-1")
	for i := 0; i < 10; i++ {
		if got := ShardFor("video-1"); got != first {
			t.Fatalf("shard must be stable: got %q then %q", first, got)
		}
	}
	if len(first) != 2 {
		t.Fatalf("shard prefix must be fixed width, got %q", first)
	}

	// And it must actually spread — a hash that returns one bucket is worse
	// than no sharding at all, because it looks like it works.
	seen := map[string]bool{}
	for i := 0; i < 500; i++ {
		seen[ShardFor(string(rune('a'+i%26))+time.Now().Format("150405.000")+string(rune(i)))] = true
	}
	if len(seen) < 20 {
		t.Fatalf("expected the shard function to spread keys, got %d buckets", len(seen))
	}
}

func TestCountsAsViewIgnoresScrubs(t *testing.T) {
	if (ViewEvent{WatchMS: 1500}).CountsAsView() {
		t.Error("a 1.5s play should not count as a view")
	}
	if !(ViewEvent{WatchMS: MinWatchMSForView}).CountsAsView() {
		t.Error("the threshold itself should count")
	}
}

func TestIsCompleted(t *testing.T) {
	for _, tc := range []struct {
		position, duration int64
		want               bool
	}{
		{0, 100000, false},
		{89000, 100000, false},
		{90000, 100000, true}, // exactly the threshold
		{100000, 100000, true},
		{5000, 0, false}, // unknown duration must not report completion
	} {
		if got := IsCompleted(tc.position, tc.duration); got != tc.want {
			t.Errorf("IsCompleted(%d, %d) = %v, want %v", tc.position, tc.duration, got, tc.want)
		}
	}
}

func TestParseReaction(t *testing.T) {
	for _, in := range []string{"like", "LIKE", " dislike ", "none"} {
		if _, err := ParseReaction(in); err != nil {
			t.Errorf("%q should parse: %v", in, err)
		}
	}
	if _, err := ParseReaction("love"); err == nil {
		t.Error("unknown reactions must be rejected rather than silently ignored")
	}
}

func TestViewEventValidation(t *testing.T) {
	if err := (ViewEvent{EventID: "e"}).Validate(); err != ErrMissingVideoID {
		t.Errorf("expected ErrMissingVideoID, got %v", err)
	}
	// Without an event ID there is no dedup key, so an at-least-once redelivery
	// would double-count. Rejecting is the only safe option.
	if err := (ViewEvent{VideoID: "v"}).Validate(); err != ErrMissingEventID {
		t.Errorf("expected ErrMissingEventID, got %v", err)
	}
	if err := (ViewEvent{VideoID: "v", EventID: "e"}).Validate(); err != nil {
		t.Errorf("valid event rejected: %v", err)
	}
}

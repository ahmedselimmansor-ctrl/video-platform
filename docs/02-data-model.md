# Data model

Three stores carry the operational load, each chosen for a different access pattern.
The schemas below are the source of truth; migrations live in
[`services/*/migrations`](../services) and [`infra/terraform/modules/spanner/schema`](../infra/terraform/modules/spanner/schema).

---

## Spanner (relational, globally consistent)

Portable-by-design: the same DDL runs on Postgres locally with the substitutions noted at
the bottom of this section.

### Users and identity

```sql
CREATE TABLE users (
  user_id        STRING(36)  NOT NULL,   -- UUIDv4, random prefix ⇒ no write hotspot
  handle         STRING(30)  NOT NULL,   -- @video-platform
  email          STRING(320) NOT NULL,
  email_verified BOOL        NOT NULL DEFAULT (false),
  display_name   STRING(100) NOT NULL,
  avatar_url     STRING(MAX),
  banner_url     STRING(MAX),
  bio            STRING(1000),
  country        STRING(2),
  role           STRING(20)  NOT NULL DEFAULT ('viewer'),  -- viewer|creator|moderator|admin
  status         STRING(20)  NOT NULL DEFAULT ('active'),  -- active|suspended|deleted
  created_at     TIMESTAMP   NOT NULL OPTIONS (allow_commit_timestamp = true),
  updated_at     TIMESTAMP   NOT NULL OPTIONS (allow_commit_timestamp = true),
) PRIMARY KEY (user_id);

CREATE UNIQUE INDEX users_by_handle ON users (handle);
CREATE UNIQUE INDEX users_by_email  ON users (email);

-- Refresh tokens rotate; a reused token invalidates its whole family.
CREATE TABLE refresh_tokens (
  user_id     STRING(36) NOT NULL,
  token_id    STRING(36) NOT NULL,
  family_id   STRING(36) NOT NULL,   -- all descendants of one login
  token_hash  BYTES(32)  NOT NULL,   -- SHA-256; the raw token is never stored
  used_at     TIMESTAMP,             -- non-null ⇒ already rotated; reuse = theft
  expires_at  TIMESTAMP  NOT NULL,
  user_agent  STRING(500),
  ip_prefix   STRING(45),
  created_at  TIMESTAMP  NOT NULL OPTIONS (allow_commit_timestamp = true),
) PRIMARY KEY (user_id, token_id),
  INTERLEAVE IN PARENT users ON DELETE CASCADE;

CREATE INDEX refresh_tokens_by_family ON refresh_tokens (family_id);
```

`refresh_tokens` is **interleaved** under `users`: physically co-located with its parent
row, so validating a refresh token is a single-split read, and deleting a user cascades
without a cross-split transaction.

### Videos

```sql
CREATE TABLE videos (
  video_id      STRING(36)  NOT NULL,
  owner_id      STRING(36)  NOT NULL,
  title         STRING(200) NOT NULL,
  description   STRING(5000),
  visibility    STRING(20)  NOT NULL DEFAULT ('private'), -- public|unlisted|private|scheduled
  status        STRING(20)  NOT NULL DEFAULT ('draft'),
      -- draft|uploading|processing|ready|failed|blocked|deleted
  duration_ms   INT64,
  category      STRING(50),
  tags          ARRAY<STRING(50)>,
  language      STRING(10),
  age_restricted BOOL       NOT NULL DEFAULT (false),
  made_for_kids BOOL        NOT NULL DEFAULT (false),

  -- Media locations, filled in by transcode-service
  source_object STRING(MAX),             -- gs://video-platform-uploads/...
  hls_manifest  STRING(MAX),             -- gs://video-platform-media/{id}/master.m3u8
  dash_manifest STRING(MAX),
  thumbnail_url STRING(MAX),
  renditions    ARRAY<STRING(20)>,       -- ['240p','360p',...]
  ladder_version INT64      NOT NULL DEFAULT (1),

  published_at  TIMESTAMP,
  scheduled_at  TIMESTAMP,
  created_at    TIMESTAMP   NOT NULL OPTIONS (allow_commit_timestamp = true),
  updated_at    TIMESTAMP   NOT NULL OPTIONS (allow_commit_timestamp = true),
  deleted_at    TIMESTAMP,               -- soft delete; purged by a lifecycle job
) PRIMARY KEY (video_id);

-- NULL_FILTERED keeps the index small: unpublished videos are not in it at all.
CREATE NULL_FILTERED INDEX videos_by_owner_published
  ON videos (owner_id, published_at DESC) STORING (title, thumbnail_url, duration_ms);

CREATE NULL_FILTERED INDEX videos_by_category_published
  ON videos (category, published_at DESC);

-- Denormalised counters, interleaved so a video + its stats is one read.
CREATE TABLE video_stats (
  video_id      STRING(36) NOT NULL,
  view_count    INT64 NOT NULL DEFAULT (0),   -- periodically reconciled from Bigtable
  like_count    INT64 NOT NULL DEFAULT (0),
  dislike_count INT64 NOT NULL DEFAULT (0),
  comment_count INT64 NOT NULL DEFAULT (0),
  updated_at    TIMESTAMP NOT NULL OPTIONS (allow_commit_timestamp = true),
) PRIMARY KEY (video_id),
  INTERLEAVE IN PARENT videos ON DELETE CASCADE;
```

`video_stats` is a **read-optimised projection**, not the write path. Increments go to
Bigtable; a Dataflow job reconciles into Spanner every 60 s. Writing counters directly to
Spanner would put a per-video row lock in the path of every view — the single hottest
operation in the product.

### Upload sessions

```sql
CREATE TABLE upload_sessions (
  session_id      STRING(36)  NOT NULL,
  user_id         STRING(36)  NOT NULL,
  video_id        STRING(36)  NOT NULL,
  idempotency_key STRING(128),
  object_name     STRING(MAX) NOT NULL,
  upload_url      STRING(MAX) NOT NULL,   -- GCS resumable session URI
  content_type    STRING(100) NOT NULL,
  declared_size   INT64       NOT NULL,
  received_size   INT64       NOT NULL DEFAULT (0),
  status          STRING(20)  NOT NULL DEFAULT ('pending'),
      -- pending|in_progress|completed|expired|aborted
  expires_at      TIMESTAMP   NOT NULL,
  completed_at    TIMESTAMP,
  created_at      TIMESTAMP   NOT NULL OPTIONS (allow_commit_timestamp = true),
) PRIMARY KEY (session_id);

CREATE UNIQUE NULL_FILTERED INDEX upload_sessions_by_idem
  ON upload_sessions (user_id, idempotency_key);
CREATE INDEX upload_sessions_by_user ON upload_sessions (user_id, created_at DESC);
```

The unique index on `(user_id, idempotency_key)` makes idempotency a **database
constraint** rather than an application check — two concurrent requests with the same key
cannot both create a session, regardless of how the pods are scheduled.

### Social graph

```sql
CREATE TABLE subscriptions (
  subscriber_id  STRING(36) NOT NULL,
  channel_id     STRING(36) NOT NULL,
  notify         STRING(10) NOT NULL DEFAULT ('all'),  -- all|personalised|none
  created_at     TIMESTAMP  NOT NULL OPTIONS (allow_commit_timestamp = true),
) PRIMARY KEY (subscriber_id, channel_id);

-- Reverse index: "who subscribes to this channel" for fan-out.
CREATE INDEX subscriptions_by_channel ON subscriptions (channel_id, created_at DESC);

CREATE TABLE playlists (
  playlist_id  STRING(36)  NOT NULL,
  owner_id     STRING(36)  NOT NULL,
  title        STRING(150) NOT NULL,
  visibility   STRING(20)  NOT NULL DEFAULT ('private'),
  item_count   INT64       NOT NULL DEFAULT (0),
  created_at   TIMESTAMP   NOT NULL OPTIONS (allow_commit_timestamp = true),
) PRIMARY KEY (playlist_id);

CREATE TABLE playlist_items (
  playlist_id  STRING(36) NOT NULL,
  position     INT64      NOT NULL,
  video_id     STRING(36) NOT NULL,
  added_at     TIMESTAMP  NOT NULL OPTIONS (allow_commit_timestamp = true),
) PRIMARY KEY (playlist_id, position),
  INTERLEAVE IN PARENT playlists ON DELETE CASCADE;
```

### Portability to Postgres

| Spanner | Postgres |
|---|---|
| `STRING(n)` / `STRING(MAX)` | `VARCHAR(n)` / `TEXT` |
| `INT64` / `BOOL` / `BYTES(n)` | `BIGINT` / `BOOLEAN` / `BYTEA` |
| `ARRAY<STRING(n)>` | `TEXT[]` |
| `allow_commit_timestamp` | `DEFAULT now()` |
| `INTERLEAVE IN PARENT` | plain FK + `ON DELETE CASCADE` |
| `NULL_FILTERED INDEX` | partial index `WHERE col IS NOT NULL` |

---

## Bigtable (wide-column, high-write)

One instance, several tables. Row key design *is* the query plan — there is no secondary
index, so each table exists to serve one access pattern.

### `video_counters`

```
Row key : {reverse(video_id)}#{metric}
Family  : c
Column  : c:total   (64-bit big-endian, ReadModifyWrite increment)
          c:{YYYYMMDD}  daily buckets, GC after 400 days
```

`reverse(video_id)` spreads sequential or prefix-similar IDs across tablets. Without it, a
batch of videos created in the same second would share a key prefix and hammer one tablet.

Counter writes use `ReadModifyWriteRow` (atomic server-side increment), which is why this
table uses **single-cluster routing** — Bigtable replication is last-write-wins per cell and
would silently drop concurrent increments across clusters.

### `watch_history`

```
Row key : {user_id}#{reverse_ts}
          reverse_ts = 9223372036854775807 - epoch_millis
Family  : w
Columns : w:video_id, w:position_ms, w:duration_ms, w:completed, w:device
GC      : maxversions=1, maxage=730d
```

"My history, newest first" is a forward range scan from `{user_id}#` with a row limit —
no sort, no filter. The reverse timestamp does the ordering for free.

### `user_feed`

```
Row key : {user_id}#{reverse_ts}#{video_id}
Family  : f
Columns : f:owner_id, f:title, f:thumbnail, f:duration_ms, f:reason
GC      : maxage=30d
```

Materialised home feed, written by `feed-service` fan-out. The row carries enough
denormalised fields to render a card without a metadata round-trip.

### Fan-out strategy

Fan-out-on-write is correct until a channel has millions of subscribers, at which point one
upload becomes millions of writes. So the strategy is **hybrid**, thresholded:

| Channel size | Strategy |
|---|---|
| < 100 k subscribers | Fan-out on **write** — push into every subscriber's `user_feed` |
| ≥ 100 k subscribers | Fan-out on **read** — the channel is "celebrity"; its recent uploads are merged into the feed at query time from a per-channel cache |

The threshold is a config value (`FEED_FANOUT_THRESHOLD`) so it can be tuned without a
deploy. Implemented in [`services/feed-service/internal/fanout`](../services/feed-service/internal/fanout).

### `subscriptions`

```
Row keys : sub#{subscriber_id}#{channel_id}     "what does this user follow"
           chan#{channel_id}#{subscriber_id}    "who follows this channel"
Family   : s
Columns  : s:channel_id | s:subscriber_id, s:notify
```

Written twice, deliberately. Both questions are on a hot path — the first on
every feed read, the second on every fan-out — and a single row key cannot
serve both. The two rows are written in one `ApplyBulk` so the graph never ends
up half-updated.

Counting subscribers is a key-only prefix scan, because Bigtable has no
`COUNT`. That cost is exactly why the fan-out threshold exists: past a certain
size you stop asking per upload and switch to read-time merge.

### `channel_uploads`

```
Row key : {channel_id}#{reverse_ts}#{video_id}
Family  : u
GC      : maxage=7d
```

Uploads from channels above the fan-out threshold, which were never written
into subscriber feeds. Read-time merge finds them here. Seven days because
beyond that a large channel's upload belongs in search, not a feed.

### `trending`

```
Row key : {country}#{rank:04d}
Family  : t
```

The rank is in the key, so a forward scan returns the ranking without a sort.
Rewritten wholesale by the analytics job rather than merged — trending is a
ranked snapshot, and merging two snapshots produces an order reflecting neither.

### `video_views_ts`

```
Row key : {shard:2}#{video_id}#{reverse_ts_minute}
Family  : v
Columns : v:count, v:unique, v:avg_watch_ms
```

Per-minute time series for the creator dashboard. `shard = hash(video_id) % 64` keeps a
viral video's writes from concentrating on one tablet.

---

## BigQuery (analytics)

Streaming inserts via Dataflow from `engagement.view` and `engagement.reaction`.

```sql
CREATE TABLE `video-platform-prod.video_platform_analytics_prod.watch_events` (
  event_id      STRING    NOT NULL,   -- client-generated; dedup key
  event_time    TIMESTAMP NOT NULL,   -- producer clock; decides the partition
  ingest_time   TIMESTAMP NOT NULL,   -- pipeline arrival; the gap is lateness
  user_id       STRING,               -- NULL for anonymous
  video_id      STRING    NOT NULL,
  session_id    STRING    NOT NULL,
  watch_ms      INT64,
  position_ms   INT64,
  rendition     STRING,               -- '720p'
  buffering_ms  INT64,
  startup_ms    INT64,                -- only on a session's first beacon
  device_type   STRING,
  country       STRING,
  referrer      STRING
)
PARTITION BY DATE(event_time)
CLUSTER BY video_id, user_id
OPTIONS (partition_expiration_days = 400);
```

Partitioning by day and clustering by `video_id` means a creator-dashboard query for one
video over one month scans ~1/12000th of the table. Without clustering the same query is a
full partition scan — the difference between cents and hundreds of dollars per query.

`require_partition_filter` is on, so a query that forgets the `event_time` predicate is
rejected rather than silently billed for the whole history. `daily_video_stats` is the view
the dashboards read, which satisfies the filter once rather than in every caller.

Rows that fail parsing or validation go to `watch_events_dead_letter` with the reason. A
dropped event is indistinguishable from one that was never sent, so landing them makes a
producer bug a query rather than an investigation.

### Dedup runs in two places

engagement-service dedupes first, on a 10-minute window that has to exceed the Pub/Sub
retry horizon — that is the guard protecting the view counter, the number creators are paid
on. Only events that survive it are published, so the analytics stream already carries each
beacon once.

The pipeline dedupes again on a 60-second window. It is not redundant: Pub/Sub can redeliver
to the *pipeline*, which nothing upstream can prevent. The window is short because a
`GroupByKey` over fixed windows emits at window close, so it is also the pipeline's
end-to-end latency — a 10-minute window here would leave every dashboard ten minutes stale
to catch a redelivery that essentially always arrives within seconds.

---

## Postgres (Cloud SQL)

Comments and notifications: moderate volume, relational, region-local.

```sql
CREATE TABLE comments (
  comment_id   UUID PRIMARY KEY DEFAULT gen_random_uuid(),
  video_id     UUID NOT NULL,
  author_id    UUID NOT NULL,
  parent_id    UUID REFERENCES comments(comment_id) ON DELETE CASCADE,
  body         TEXT NOT NULL CHECK (length(body) BETWEEN 1 AND 10000),
  like_count   INTEGER NOT NULL DEFAULT 0,
  reply_count  INTEGER NOT NULL DEFAULT 0,
  status       TEXT NOT NULL DEFAULT 'visible',  -- visible|held|removed
  created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
  edited_at    TIMESTAMPTZ
);

-- Top-level comments for a video, newest first.
CREATE INDEX comments_video_recent ON comments (video_id, created_at DESC)
  WHERE parent_id IS NULL AND status = 'visible';
CREATE INDEX comments_thread ON comments (parent_id, created_at)
  WHERE status = 'visible';

CREATE TABLE notifications (
  notification_id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
  user_id      UUID NOT NULL,
  kind         TEXT NOT NULL,        -- upload|reply|mention|milestone|system
  payload      JSONB NOT NULL,
  read_at      TIMESTAMPTZ,
  created_at   TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX notifications_unread ON notifications (user_id, created_at DESC)
  WHERE read_at IS NULL;
```

Partial indexes throughout: an index that only covers visible top-level comments is a
fraction of the size of one covering every row, and it is the only shape the query ever
takes.

---

## Redis (Memorystore)

| Key | Type | TTL | Purpose |
|---|---|---|---|
| `video:meta:{id}` | Hash | 300 s | Watch-page metadata cache |
| `video:stats:{id}` | Hash | 10 s | Counter read cache |
| `user:session:{jti}` | String | 900 s | Revocation check |
| `rl:{scope}:{subject}` | Hash | 2× window | Token-bucket state |
| `idem:{key}` | String | 24 h | Idempotency response cache |
| `feed:hot:{user_id}` | List | 60 s | Pre-rendered first feed page |
| `trending:{country}` | ZSet | 300 s | Trending leaderboard |

Cache invalidation is **write-through on the owning service**: any mutation to a video
deletes `video:meta:{id}` in the same code path that commits to Spanner. Failure to
invalidate is bounded by the TTL, which is why every TTL here is short.

-- video-service schema. Spanner equivalent: docs/02-data-model.md.

CREATE TABLE videos (
    video_id       UUID PRIMARY KEY,
    owner_id       UUID         NOT NULL,
    title          VARCHAR(200) NOT NULL,
    description    VARCHAR(5000),
    visibility     VARCHAR(20)  NOT NULL DEFAULT 'private'
        CHECK (visibility IN ('public','unlisted','private','scheduled')),
    status         VARCHAR(20)  NOT NULL DEFAULT 'draft'
        CHECK (status IN ('draft','uploading','processing','ready','failed','blocked','deleted')),
    duration_ms    BIGINT,
    category       VARCHAR(50),
    tags           TEXT[]       NOT NULL DEFAULT '{}',
    language       VARCHAR(10),
    age_restricted BOOLEAN      NOT NULL DEFAULT false,
    made_for_kids  BOOLEAN      NOT NULL DEFAULT false,

    source_object  TEXT,
    hls_manifest   TEXT,
    dash_manifest  TEXT,
    thumbnail_url  TEXT,
    renditions     TEXT[]       NOT NULL DEFAULT '{}',
    ladder_version BIGINT       NOT NULL DEFAULT 1,
    failure_reason TEXT,

    published_at   TIMESTAMPTZ,
    scheduled_at   TIMESTAMPTZ,
    created_at     TIMESTAMPTZ  NOT NULL DEFAULT now(),
    updated_at     TIMESTAMPTZ  NOT NULL DEFAULT now(),
    -- Soft delete: media objects are removed by a lifecycle job after the
    -- retention window, so an accidental delete stays recoverable.
    deleted_at     TIMESTAMPTZ
);

-- The channel page: keyset pagination on (published_at, video_id).
-- Partial, because unpublished videos are never in this query and including
-- them would double the index for nothing.
CREATE INDEX videos_by_owner_published
    ON videos (owner_id, published_at DESC, video_id DESC)
    WHERE deleted_at IS NULL AND status = 'ready' AND visibility = 'public';

-- The creator's own library, which does include drafts.
CREATE INDEX videos_by_owner_created
    ON videos (owner_id, created_at DESC, video_id DESC)
    WHERE deleted_at IS NULL;

CREATE INDEX videos_by_category_published
    ON videos (category, published_at DESC)
    WHERE deleted_at IS NULL AND status = 'ready' AND visibility = 'public';

-- Backs the scheduled-publication poller. Tiny, because it only ever contains
-- videos that are waiting to go live.
CREATE INDEX videos_due_for_publication
    ON videos (scheduled_at)
    WHERE visibility = 'scheduled' AND status = 'ready' AND deleted_at IS NULL;

-- Read-optimised projection of the Bigtable counters, reconciled by a Dataflow
-- job every 60s. Counter increments never touch this table: putting a per-video
-- row lock in the path of every view would be the single worst thing we could
-- do to the watch path.
CREATE TABLE video_stats (
    video_id      UUID PRIMARY KEY REFERENCES videos(video_id) ON DELETE CASCADE,
    view_count    BIGINT      NOT NULL DEFAULT 0,
    like_count    BIGINT      NOT NULL DEFAULT 0,
    dislike_count BIGINT      NOT NULL DEFAULT 0,
    comment_count BIGINT      NOT NULL DEFAULT 0,
    updated_at    TIMESTAMPTZ NOT NULL DEFAULT now()
);

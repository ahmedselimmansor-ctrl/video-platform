-- Comments.
--
-- Postgres rather than Bigtable: the volume is moderate, a thread is a
-- self-join, and read-your-writes matters. See docs/02-data-model.md.

CREATE TABLE IF NOT EXISTS comments (
    comment_id  UUID PRIMARY KEY,
    video_id    UUID        NOT NULL,
    author_id   UUID        NOT NULL,
    -- Nesting is capped at one level in the service layer. ON DELETE CASCADE
    -- is a backstop only: normal deletion is soft, so a removed parent keeps
    -- its thread intact.
    parent_id   UUID        REFERENCES comments(comment_id) ON DELETE CASCADE,
    body        TEXT        NOT NULL,
    like_count  BIGINT      NOT NULL DEFAULT 0,
    reply_count BIGINT      NOT NULL DEFAULT 0,
    status      VARCHAR(20) NOT NULL DEFAULT 'visible'
        CHECK (status IN ('visible','held','removed')),
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    edited_at   TIMESTAMPTZ,

    -- A removed comment has its body blanked, so the length check has to
    -- permit empty for exactly that case.
    CONSTRAINT comments_body_length
        CHECK (status = 'removed' OR (char_length(body) BETWEEN 1 AND 10000))
);

-- The top-level list: keyset pagination on (created_at, comment_id).
-- Partial, because removed comments are never returned and indexing them would
-- grow the index without bound on a heavily-moderated video.
CREATE INDEX IF NOT EXISTS comments_video_recent
    ON comments (video_id, created_at DESC, comment_id DESC)
    WHERE parent_id IS NULL AND status <> 'removed';

-- A thread, oldest first: a conversation reads forwards.
CREATE INDEX IF NOT EXISTS comments_thread
    ON comments (parent_id, created_at ASC, comment_id ASC)
    WHERE status <> 'removed';

-- Backs the "my comments" view and moderation tooling.
CREATE INDEX IF NOT EXISTS comments_by_author
    ON comments (author_id, created_at DESC);

-- The moderation queue. Tiny, because it only ever holds comments awaiting
-- review.
CREATE INDEX IF NOT EXISTS comments_held
    ON comments (created_at)
    WHERE status = 'held';

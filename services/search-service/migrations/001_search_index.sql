-- Full-text search over the videos table.
--
-- The vector is a generated column rather than a trigger: it cannot drift from
-- the row it describes, and there is no trigger to forget when someone writes
-- a bulk update.

ALTER TABLE videos
    ADD COLUMN IF NOT EXISTS search_vector tsvector
    GENERATED ALWAYS AS (
        -- Weights drive ts_rank_cd. A term in the title is a much stronger
        -- signal of relevance than the same term buried in a description, and
        -- without weighting a keyword-stuffed description outranks an exact
        -- title match every time.
        setweight(to_tsvector('english', coalesce(title, '')), 'A') ||
        setweight(to_tsvector('english', coalesce(array_to_string(tags, ' '), '')), 'B') ||
        setweight(to_tsvector('english', coalesce(category, '')), 'C') ||
        setweight(to_tsvector('english', coalesce(description, '')), 'D')
    ) STORED;

-- GIN, not GiST: GIN is slower to update and larger on disk, but it is several
-- times faster to query, and this table is read far more than it is written.
--
-- Partial, because search only ever looks at public ready videos. Indexing
-- drafts would inflate the index for rows the query can never return.
CREATE INDEX IF NOT EXISTS videos_search_idx
    ON videos USING GIN (search_vector)
    WHERE status = 'ready' AND visibility = 'public' AND deleted_at IS NULL;

-- Trigram index for handle and title autocomplete, where the user has typed a
-- fragment rather than a word and full-text stemming does not help.
CREATE EXTENSION IF NOT EXISTS pg_trgm;

CREATE INDEX IF NOT EXISTS videos_title_trgm_idx
    ON videos USING GIN (title gin_trgm_ops)
    WHERE status = 'ready' AND visibility = 'public' AND deleted_at IS NULL;

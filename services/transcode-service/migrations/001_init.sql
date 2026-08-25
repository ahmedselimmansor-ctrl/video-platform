-- transcode-service schema.

CREATE TABLE IF NOT EXISTS transcode_jobs (
    video_id        UUID        NOT NULL,
    ladder_version  BIGINT      NOT NULL,
    provider_job_id TEXT        NOT NULL,
    status          VARCHAR(20) NOT NULL DEFAULT 'queued'
        CHECK (status IN ('queued','running','succeeded','failed')),
    renditions      TEXT[]      NOT NULL DEFAULT '{}',
    failure_reason  TEXT,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT now(),

    -- (video_id, ladder_version) is the idempotency key for the whole
    -- pipeline: a redelivered video.uploaded event finds this row and returns
    -- rather than paying to encode the same video twice.
    PRIMARY KEY (video_id, ladder_version)
);

-- Used by the completion handler, which only knows the provider's job name.
CREATE UNIQUE INDEX IF NOT EXISTS transcode_jobs_by_provider_id
    ON transcode_jobs (provider_job_id);

-- Backs the "stuck in processing" alert in docs/05-runbook.md. Partial, because
-- finished jobs are never scanned for staleness.
CREATE INDEX IF NOT EXISTS transcode_jobs_in_flight
    ON transcode_jobs (updated_at)
    WHERE status IN ('queued','running');

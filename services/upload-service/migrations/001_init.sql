-- upload-service schema.
--
-- Runs on Postgres locally and on Cloud SQL. The Spanner equivalent is in
-- infra/terraform/modules/spanner/schema; the type substitutions are listed in
-- docs/02-data-model.md.

CREATE TABLE IF NOT EXISTS upload_sessions (
    session_id      UUID PRIMARY KEY,
    user_id         UUID        NOT NULL,
    video_id        UUID        NOT NULL,
    idempotency_key VARCHAR(128),
    object_name     TEXT        NOT NULL,
    upload_url      TEXT        NOT NULL,
    content_type    VARCHAR(100) NOT NULL,
    declared_size   BIGINT      NOT NULL CHECK (declared_size > 0),
    received_size   BIGINT      NOT NULL DEFAULT 0 CHECK (received_size >= 0),
    status          VARCHAR(20) NOT NULL DEFAULT 'pending'
        CHECK (status IN ('pending','in_progress','completed','expired','aborted')),
    expires_at      TIMESTAMPTZ NOT NULL,
    completed_at    TIMESTAMPTZ,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- Idempotency as a database constraint rather than an application check: two
-- concurrent requests carrying the same key cannot both create a session, no
-- matter which pods they land on. See docs/01-system-design.md#idempotency-keys.
CREATE UNIQUE INDEX IF NOT EXISTS upload_sessions_by_idem
    ON upload_sessions (user_id, idempotency_key)
    WHERE idempotency_key IS NOT NULL;

-- Backs the per-user quota check, which is a count over a rolling window.
CREATE INDEX IF NOT EXISTS upload_sessions_by_user_created
    ON upload_sessions (user_id, created_at DESC);

-- Backs the reaper. Partial, because finished sessions are never reaped and
-- including them would make the index grow without bound.
CREATE INDEX IF NOT EXISTS upload_sessions_expiring
    ON upload_sessions (expires_at)
    WHERE status IN ('pending','in_progress');

-- An object can only ever belong to one session; a duplicate would mean two
-- users could be told they own the same staging object.
CREATE UNIQUE INDEX IF NOT EXISTS upload_sessions_by_object
    ON upload_sessions (object_name);

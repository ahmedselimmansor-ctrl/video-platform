-- identity-service schema.
-- The Spanner equivalent is in infra/terraform/modules/spanner/schema; the type
-- substitutions are listed in docs/02-data-model.md.

CREATE TABLE users (
    user_id           UUID PRIMARY KEY,
    handle            VARCHAR(30)  NOT NULL,
    email             VARCHAR(320) NOT NULL,
    email_verified    BOOLEAN      NOT NULL DEFAULT false,
    password_hash     VARCHAR(100),          -- NULL for OAuth-only accounts
    display_name      VARCHAR(100) NOT NULL,
    avatar_url        TEXT,
    banner_url        TEXT,
    bio               VARCHAR(1000),
    country           CHAR(2),
    role              VARCHAR(20)  NOT NULL DEFAULT 'viewer'
        CHECK (role IN ('viewer','creator','moderator','admin')),
    status            VARCHAR(20)  NOT NULL DEFAULT 'active'
        CHECK (status IN ('active','suspended','deleted')),
    subscriber_count  BIGINT       NOT NULL DEFAULT 0,
    verified          BOOLEAN      NOT NULL DEFAULT false,
    -- Revocation watermark: every access token issued before this instant is
    -- treated as revoked. One column instead of an unbounded blocklist.
    tokens_valid_from TIMESTAMPTZ,
    created_at        TIMESTAMPTZ  NOT NULL DEFAULT now(),
    updated_at        TIMESTAMPTZ  NOT NULL DEFAULT now()
);

-- Case-insensitive uniqueness: @VideoPlatform and @videoplatform must not be different people.
CREATE UNIQUE INDEX users_by_handle ON users (lower(handle));
CREATE UNIQUE INDEX users_by_email  ON users (lower(email));

CREATE TABLE refresh_tokens (
    token_id    UUID PRIMARY KEY,
    user_id     UUID        NOT NULL REFERENCES users(user_id) ON DELETE CASCADE,
    family_id   UUID        NOT NULL,
    -- SHA-256 hex of the raw token. The raw value is returned to the client
    -- once and never stored, so a database disclosure yields nothing usable.
    token_hash  CHAR(64)    NOT NULL,
    used_at     TIMESTAMPTZ,
    revoked_at  TIMESTAMPTZ,
    expires_at  TIMESTAMPTZ NOT NULL,
    user_agent  VARCHAR(500),
    ip_prefix   VARCHAR(45),
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- The lookup path: a presented token is found by hash, never by raw value.
CREATE UNIQUE INDEX refresh_tokens_by_hash ON refresh_tokens (token_hash);

-- Family revocation on reuse detection has to be immediate, so it gets an index.
CREATE INDEX refresh_tokens_by_family ON refresh_tokens (family_id)
    WHERE revoked_at IS NULL;

CREATE INDEX refresh_tokens_by_user ON refresh_tokens (user_id, created_at DESC);

-- Backs the cleanup job. Without it the table grows without bound.
CREATE INDEX refresh_tokens_expiring ON refresh_tokens (expires_at);

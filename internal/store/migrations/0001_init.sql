CREATE TABLE api_keys (
    id          BIGSERIAL PRIMARY KEY,
    name        TEXT        NOT NULL,
    key_hash    TEXT        NOT NULL UNIQUE,   -- sha256 hex of the plaintext key
    key_prefix  TEXT        NOT NULL,          -- first characters, for humans
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    revoked_at  TIMESTAMPTZ
);

CREATE TABLE usage_events (
    id                BIGSERIAL PRIMARY KEY,
    request_id        TEXT        NOT NULL,
    api_key_id        BIGINT      NOT NULL REFERENCES api_keys(id),
    model             TEXT        NOT NULL,
    upstream_model    TEXT        NOT NULL,
    provider          TEXT        NOT NULL,
    stream            BOOLEAN     NOT NULL,
    status            TEXT        NOT NULL CHECK (status IN ('completed', 'error', 'cancelled')),
    finish_reason     TEXT,
    prompt_tokens     INTEGER     NOT NULL DEFAULT 0,
    completion_tokens INTEGER     NOT NULL DEFAULT 0,
    usage_source      TEXT        NOT NULL CHECK (usage_source IN ('provider', 'estimated')),
    latency_ms        INTEGER     NOT NULL,
    ttft_ms           INTEGER,
    created_at        TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX usage_events_api_key_created_idx ON usage_events (api_key_id, created_at DESC);

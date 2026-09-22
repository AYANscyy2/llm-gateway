-- Response cache (Phase 6). Two tiers share one table: the exact tier is
-- the (key_id, request_hash) unique index; the semantic tier is the HNSW
-- index over embedding, which is NULL until Phase 6b starts writing
-- vectors. Scope is per API key: every lookup filters on key_id.
CREATE EXTENSION IF NOT EXISTS vector;

CREATE TABLE cache_entries (
    id              BIGSERIAL    PRIMARY KEY,
    key_id          BIGINT       NOT NULL REFERENCES api_keys(id) ON DELETE CASCADE,
    model           TEXT         NOT NULL,             -- client-facing model name
    params_hash     TEXT         NOT NULL,             -- sha256 hex of the canonical sampling params
    request_hash    TEXT         NOT NULL,             -- sha256 hex of canonical (params, messages)
    embedding_model TEXT,                              -- which model produced embedding; lookups filter on it
    embedding       vector(1536),                      -- dimension is fixed here; config must match (checked at startup)
    response        JSONB        NOT NULL,             -- full chat.completion; id/created are replaced on serve
    usage           JSONB        NOT NULL,             -- token counts of the original upstream call
    created_at      TIMESTAMPTZ  NOT NULL,             -- from the gateway's clock, not now(), so expiry is testable
    expires_at      TIMESTAMPTZ  NOT NULL,
    hit_count       INTEGER      NOT NULL DEFAULT 0,
    -- A vector never exists without the name of the model that made it.
    CONSTRAINT cache_entries_embedding_pair CHECK ((embedding IS NULL) = (embedding_model IS NULL))
);

-- Exact tier: one row per (key, canonical request); concurrent misses upsert.
CREATE UNIQUE INDEX cache_entries_exact_idx ON cache_entries (key_id, request_hash);
-- Janitor batches.
CREATE INDEX cache_entries_expires_idx ON cache_entries (expires_at);
-- Semantic tier: HNSW with cosine distance. Rows with a NULL embedding are
-- not in the index. m/ef_construction are pgvector's defaults, stated so
-- they are a choice.
CREATE INDEX cache_entries_embedding_idx ON cache_entries
    USING hnsw (embedding vector_cosine_ops) WITH (m = 16, ef_construction = 64);

-- Usage rows learn the cache outcome and money. Costs are integer nano-USD
-- (1e-9 USD) so sums are exact.
ALTER TABLE usage_events DROP CONSTRAINT usage_events_status_check;
ALTER TABLE usage_events ADD CONSTRAINT usage_events_status_check
    CHECK (status IN ('completed', 'error', 'cancelled', 'rate_limited', 'cache_hit'));
ALTER TABLE usage_events
    ADD COLUMN cache_result           TEXT    CHECK (cache_result IN ('exact-hit', 'semantic-hit', 'miss', 'bypass')),
    ADD COLUMN cache_similarity       REAL,
    ADD COLUMN cost_nanousd           BIGINT  NOT NULL DEFAULT 0,
    ADD COLUMN saved_cost_nanousd     BIGINT  NOT NULL DEFAULT 0,
    ADD COLUMN embedding_tokens       INTEGER NOT NULL DEFAULT 0,
    ADD COLUMN embedding_cost_nanousd BIGINT  NOT NULL DEFAULT 0;

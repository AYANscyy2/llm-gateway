-- One row per client request still; the attempt log records every upstream
-- try (provider, upstream model, outcome, status, latency) as a JSONB array.
-- Rows written before this migration were single attempts. Requests the
-- gateway's own limiter rejected have attempts = 0 and no log.
ALTER TABLE usage_events
    ADD COLUMN attempts    INTEGER NOT NULL DEFAULT 1 CHECK (attempts >= 0),
    ADD COLUMN attempt_log JSONB;

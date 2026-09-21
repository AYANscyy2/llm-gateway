-- Per-key rate limits. NULL means "use the gateway's configured default".
ALTER TABLE api_keys
    ADD COLUMN rpm_limit INTEGER CHECK (rpm_limit > 0),
    ADD COLUMN tpm_limit INTEGER CHECK (tpm_limit > 0);

-- Requests rejected by the gateway's own limiter leave a row too.
ALTER TABLE usage_events DROP CONSTRAINT usage_events_status_check;
ALTER TABLE usage_events ADD CONSTRAINT usage_events_status_check
    CHECK (status IN ('completed', 'error', 'cancelled', 'rate_limited'));

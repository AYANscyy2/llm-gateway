-- Move the cached response and usage payload out of cache_entries.
--
-- The semantic lookup orders by `embedding <=> $1` with a LIMIT 1, but the
-- planner costs that index path as if it returns every row the WHERE clause
-- matches: the LIMIT is applied above the scan and never reaches the index
-- path's estimate. The price of that imagined work is heap fetches, so the
-- wider the row, the more expensive the vector index looks -- while a
-- sequential scan's real cost, detoasting N vectors and computing N
-- 1536-dimension distances, is costed at almost nothing.
--
-- Measured on the benchmark's own table (3,748 entries, one key, identical
-- vectors and an identical HNSW index in both cases; DECISIONS #41):
--
--   response/usage in cache_entries   heap 572 pages   Seq Scan       26.9 ms
--   payload moved to a side table     heap 125 pages   HNSW Index     1.5 ms
--
-- So the fix is to keep the table the vector lives on narrow. Nothing about
-- the query changes; the planner simply stops preferring a scan of it.
CREATE TABLE cache_payloads (
    entry_id BIGINT PRIMARY KEY REFERENCES cache_entries(id) ON DELETE CASCADE,
    response JSONB NOT NULL,   -- full chat.completion; id/created replaced on serve
    usage    JSONB NOT NULL    -- token counts of the original upstream call
);

INSERT INTO cache_payloads (entry_id, response, usage)
SELECT id, response, usage FROM cache_entries;

ALTER TABLE cache_entries DROP COLUMN response, DROP COLUMN usage;

-- DROP COLUMN only marks the attributes dropped: the bytes stay in every
-- existing tuple until something rewrites the table, and until then the
-- heap is exactly as wide as it was and the planner keeps choosing the
-- sequential scan. A no-op type change forces that rewrite here, inside
-- the migration's transaction, so the fix takes effect on upgrade and not
-- at some later vacuum. VACUUM FULL would do it too but cannot run in a
-- transaction block.
ALTER TABLE cache_entries ALTER COLUMN hit_count TYPE INTEGER USING hit_count;

package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/pgvector/pgvector-go"

	"llmgw/internal/cache"
)

// GetExact returns the live entry for (keyID, requestHash), or nil. The
// caller passes now so expiry is decided by the gateway's clock.
func (s *Store) GetExact(ctx context.Context, keyID int64, requestHash string, now time.Time) (*cache.Entry, error) {
	var e cache.Entry
	var response, usage []byte
	err := s.pool.QueryRow(ctx, `
		SELECT e.id, e.key_id, e.model, e.params_hash, e.request_hash, p.response, p.usage, e.created_at, e.expires_at, e.hit_count
		FROM cache_entries e JOIN cache_payloads p ON p.entry_id = e.id
		WHERE e.key_id = $1 AND e.request_hash = $2 AND e.expires_at > $3`,
		keyID, requestHash, now,
	).Scan(&e.ID, &e.KeyID, &e.Model, &e.ParamsHash, &e.RequestHash, &response, &usage, &e.CreatedAt, &e.ExpiresAt, &e.HitCount)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("store: cache lookup: %w", err)
	}
	if err := json.Unmarshal(response, &e.Response); err != nil {
		return nil, fmt.Errorf("store: cache entry %d: decode response: %w", e.ID, err)
	}
	if err := json.Unmarshal(usage, &e.Usage); err != nil {
		return nil, fmt.Errorf("store: cache entry %d: decode usage: %w", e.ID, err)
	}
	return &e, nil
}

// GetSemantic returns the nearest live entry under the query's key,
// model, params and embedding model, with its cosine similarity, or nil.
//
// pgvector's HNSW scan finds the ef_search nearest vectors first and
// applies the WHERE clause afterwards, so when another key's entries
// crowd the neighbourhood the wanted row can be outside the candidate
// set and the query returns nothing. hnsw.iterative_scan (pgvector ≥
// 0.8) keeps walking the graph until LIMIT rows pass the filter or
// max_scan_tuples has been examined, which bounds the worst case: a
// buried row past that bound is a miss, never a wrong hit. The settings
// are SET LOCAL via set_config so they live and die with this
// transaction, and relaxed_order is enough because the caller checks the
// similarity against the threshold anyway.
func (s *Store) GetSemantic(ctx context.Context, q cache.SemanticQuery) (*cache.Entry, float64, error) {
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, 0, fmt.Errorf("store: cache semantic lookup: begin: %w", err)
	}
	defer tx.Rollback(context.WithoutCancel(ctx)) //nolint:errcheck
	for _, kv := range [][2]string{
		{"hnsw.iterative_scan", "relaxed_order"},
		{"hnsw.ef_search", strconv.Itoa(q.EFSearch)},
		{"hnsw.max_scan_tuples", strconv.Itoa(q.MaxScanTuples)},
	} {
		if _, err := tx.Exec(ctx, `SELECT set_config($1, $2, true)`, kv[0], kv[1]); err != nil {
			return nil, 0, fmt.Errorf("store: cache semantic lookup: %s: %w", kv[0], err)
		}
	}
	var e cache.Entry
	var response, usage []byte
	var distance float64
	vec := pgvector.NewVector(q.Vector)
	// The ordering scan touches only cache_entries, which carries no
	// payload (migration 0005): the planner prices this index path as if
	// it returns every matching row, so every byte in that table is a
	// byte it charges the vector index for. The winning row's payload is
	// then one primary-key lookup, costed at 8 units (DECISIONS #41).
	err = tx.QueryRow(ctx, `
		WITH nearest AS (
			SELECT id, key_id, model, params_hash, request_hash, embedding_model, created_at, expires_at, hit_count,
			       embedding <=> $1 AS distance
			FROM cache_entries
			WHERE key_id = $2 AND model = $3 AND params_hash = $4 AND embedding_model = $5 AND expires_at > $6
			ORDER BY embedding <=> $1
			LIMIT 1
		)
		SELECT n.id, n.key_id, n.model, n.params_hash, n.request_hash, n.embedding_model, p.response, p.usage,
		       n.created_at, n.expires_at, n.hit_count, n.distance
		FROM nearest n JOIN cache_payloads p ON p.entry_id = n.id`,
		vec, q.KeyID, q.Model, q.ParamsHash, q.EmbeddingModel, q.Now,
	).Scan(&e.ID, &e.KeyID, &e.Model, &e.ParamsHash, &e.RequestHash, &e.EmbeddingModel, &response, &usage, &e.CreatedAt, &e.ExpiresAt, &e.HitCount, &distance)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, 0, nil
	}
	if err != nil {
		return nil, 0, fmt.Errorf("store: cache semantic lookup: %w", err)
	}
	if err := json.Unmarshal(response, &e.Response); err != nil {
		return nil, 0, fmt.Errorf("store: cache entry %d: decode response: %w", e.ID, err)
	}
	if err := json.Unmarshal(usage, &e.Usage); err != nil {
		return nil, 0, fmt.Errorf("store: cache entry %d: decode usage: %w", e.ID, err)
	}
	// <=> is cosine distance; similarity is its complement.
	return &e, 1 - distance, nil
}

// PutEntry inserts or refreshes the entry for (key_id, request_hash). A
// refresh replaces the response and restarts the TTL and hit count: two
// concurrent misses for the same request both write, and the last one
// wins, which is fine because both answers were valid. An entry with no
// Embedding stores NULLs and is visible to the exact tier only.
func (s *Store) PutEntry(ctx context.Context, e cache.Entry) error {
	response, err := json.Marshal(e.Response)
	if err != nil {
		return fmt.Errorf("store: encode cache response: %w", err)
	}
	usage, err := json.Marshal(e.Usage)
	if err != nil {
		return fmt.Errorf("store: encode cache usage: %w", err)
	}
	// jsonb parameters go as strings: pgx would send []byte as bytea. The
	// vector goes as pgvector.Vector, which the registered codec encodes
	// in binary; a nil pointer is SQL NULL.
	var embModel *string
	var emb *pgvector.Vector
	if e.Embedding != nil {
		embModel = &e.EmbeddingModel
		v := pgvector.NewVector(e.Embedding)
		emb = &v
	}
	// Both rows in one statement: the CTE upserts the entry and returns
	// its id (RETURNING fires for the UPDATE branch too), and the payload
	// upsert uses it. One round trip, and the two tables cannot diverge
	// because a single statement is atomic.
	_, err = s.pool.Exec(ctx, `
		WITH entry AS (
			INSERT INTO cache_entries (key_id, model, params_hash, request_hash, embedding_model, embedding, created_at, expires_at)
			VALUES ($1, $2, $3, $4, $5, $6, $9, $10)
			ON CONFLICT (key_id, request_hash) DO UPDATE SET
				embedding_model = EXCLUDED.embedding_model, embedding = EXCLUDED.embedding,
				created_at = EXCLUDED.created_at, expires_at = EXCLUDED.expires_at, hit_count = 0
			RETURNING id
		)
		INSERT INTO cache_payloads (entry_id, response, usage)
		SELECT id, $7, $8 FROM entry
		ON CONFLICT (entry_id) DO UPDATE SET response = EXCLUDED.response, usage = EXCLUDED.usage`,
		e.KeyID, e.Model, e.ParamsHash, e.RequestHash, embModel, emb, string(response), string(usage), e.CreatedAt, e.ExpiresAt)
	if err != nil {
		return fmt.Errorf("store: cache upsert: %w", err)
	}
	return nil
}

// IncrementHits counts one hit on an entry.
func (s *Store) IncrementHits(ctx context.Context, id int64) error {
	if _, err := s.pool.Exec(ctx, `UPDATE cache_entries SET hit_count = hit_count + 1 WHERE id = $1`, id); err != nil {
		return fmt.Errorf("store: cache hit count: %w", err)
	}
	return nil
}

// DeleteExpired removes up to limit entries that expired before now and
// reports how many it removed. SKIP LOCKED lets two gateway replicas sweep
// concurrently without blocking on each other's batch.
func (s *Store) DeleteExpired(ctx context.Context, now time.Time, limit int) (int, error) {
	tag, err := s.pool.Exec(ctx, `
		DELETE FROM cache_entries WHERE id IN (
			SELECT id FROM cache_entries WHERE expires_at <= $1 LIMIT $2 FOR UPDATE SKIP LOCKED)`,
		now, limit)
	if err != nil {
		return 0, fmt.Errorf("store: cache sweep: %w", err)
	}
	return int(tag.RowsAffected()), nil
}

// VectorDims reports the dimension of cache_entries.embedding. pgvector
// stores the dimension as the column's type modifier, so it can be read
// from the catalog without touching the vector type itself.
func (s *Store) VectorDims(ctx context.Context) (int, error) {
	var dims int
	err := s.pool.QueryRow(ctx, `
		SELECT atttypmod FROM pg_attribute
		WHERE attrelid = 'cache_entries'::regclass AND attname = 'embedding'`).Scan(&dims)
	if err != nil {
		return 0, fmt.Errorf("store: read embedding column dimension: %w", err)
	}
	if dims <= 0 {
		return 0, errors.New("store: cache_entries.embedding has no fixed dimension")
	}
	return dims, nil
}

package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"llmgw/internal/cache"
)

// GetExact returns the live entry for (keyID, requestHash), or nil. The
// caller passes now so expiry is decided by the gateway's clock.
func (s *Store) GetExact(ctx context.Context, keyID int64, requestHash string, now time.Time) (*cache.Entry, error) {
	var e cache.Entry
	var response, usage []byte
	err := s.pool.QueryRow(ctx, `
		SELECT id, key_id, model, params_hash, request_hash, response, usage, created_at, expires_at, hit_count
		FROM cache_entries
		WHERE key_id = $1 AND request_hash = $2 AND expires_at > $3`,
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

// PutEntry inserts or refreshes the entry for (key_id, request_hash). A
// refresh replaces the response and restarts the TTL and hit count: two
// concurrent misses for the same request both write, and the last one
// wins, which is fine because both answers were valid.
func (s *Store) PutEntry(ctx context.Context, e cache.Entry) error {
	response, err := json.Marshal(e.Response)
	if err != nil {
		return fmt.Errorf("store: encode cache response: %w", err)
	}
	usage, err := json.Marshal(e.Usage)
	if err != nil {
		return fmt.Errorf("store: encode cache usage: %w", err)
	}
	// jsonb parameters go as strings: pgx would send []byte as bytea.
	_, err = s.pool.Exec(ctx, `
		INSERT INTO cache_entries (key_id, model, params_hash, request_hash, response, usage, created_at, expires_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
		ON CONFLICT (key_id, request_hash) DO UPDATE SET
			response = EXCLUDED.response, usage = EXCLUDED.usage,
			created_at = EXCLUDED.created_at, expires_at = EXCLUDED.expires_at, hit_count = 0`,
		e.KeyID, e.Model, e.ParamsHash, e.RequestHash, string(response), string(usage), e.CreatedAt, e.ExpiresAt)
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

// Package store is the Postgres persistence layer: API keys and usage
// events. It owns the pool and the schema migrations.
package store

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	pgxvector "github.com/pgvector/pgvector-go/pgx"
)

// Store wraps a pgx pool.
type Store struct {
	pool *pgxpool.Pool
}

// Open connects and verifies the connection. maxConns 0 keeps pgx's default.
func Open(ctx context.Context, url string, maxConns int32) (*Store, error) {
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		return nil, fmt.Errorf("store: parse database url: %w", err)
	}
	if maxConns > 0 {
		cfg.MaxConns = maxConns
	}
	cfg.ConnConfig.ConnectTimeout = 5 * time.Second
	cfg.AfterConnect = registerVector
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("store: create pool: %w", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("store: ping: %w", err)
	}
	return &Store{pool: pool}, nil
}

// Close releases all connections. It blocks until in-use connections are
// returned, so call it after the HTTP server has drained.
func (s *Store) Close() { s.pool.Close() }

// registerVector teaches a new connection the pgvector binary codec, so
// []float32 goes over the wire as 4 bytes per element instead of text.
// pgx type maps are per connection, which is why this is an AfterConnect
// hook and not a one-time call. On a database that has not run migration
// 0004 yet the type does not exist; that is not an error here, because
// this same pool is what runs the migration. Migrate resets the pool
// afterwards so every later connection registers.
func registerVector(ctx context.Context, conn *pgx.Conn) error {
	var exists bool
	if err := conn.QueryRow(ctx, `SELECT to_regtype('vector') IS NOT NULL`).Scan(&exists); err != nil {
		return fmt.Errorf("store: probe vector type: %w", err)
	}
	if !exists {
		return nil
	}
	if err := pgxvector.RegisterTypes(ctx, conn); err != nil {
		return fmt.Errorf("store: register vector types: %w", err)
	}
	return nil
}

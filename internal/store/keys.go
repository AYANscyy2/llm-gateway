package store

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// KeyPrefix marks gateway keys so they're recognizable in config and logs.
const KeyPrefix = "llmgw_"

// ErrKeyNotFound covers unknown and revoked keys alike; callers must not
// distinguish them to the client.
var ErrKeyNotFound = errors.New("api key not found")

// Key is a stored API key. It never carries the plaintext or the hash.
type Key struct {
	ID        int64
	Name      string
	Prefix    string
	CreatedAt time.Time
}

// HashKey is the one-way transform applied before any storage or lookup.
func HashKey(plaintext string) string {
	sum := sha256.Sum256([]byte(plaintext))
	return hex.EncodeToString(sum[:])
}

// CreateKey generates a new key, stores its hash, and returns the plaintext
// exactly once.
func (s *Store) CreateKey(ctx context.Context, name string) (plaintext string, key Key, err error) {
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", Key{}, fmt.Errorf("store: generate key: %w", err)
	}
	plaintext = KeyPrefix + base64.RawURLEncoding.EncodeToString(raw[:])
	prefix := plaintext[:len(KeyPrefix)+6]
	key = Key{Name: name, Prefix: prefix}
	err = s.pool.QueryRow(ctx,
		`INSERT INTO api_keys (name, key_hash, key_prefix) VALUES ($1, $2, $3) RETURNING id, created_at`,
		name, HashKey(plaintext), prefix,
	).Scan(&key.ID, &key.CreatedAt)
	if err != nil {
		return "", Key{}, fmt.Errorf("store: insert key: %w", err)
	}
	return plaintext, key, nil
}

// LookupKey resolves a plaintext key to its record, or ErrKeyNotFound.
func (s *Store) LookupKey(ctx context.Context, plaintext string) (Key, error) {
	var k Key
	err := s.pool.QueryRow(ctx,
		`SELECT id, name, key_prefix, created_at FROM api_keys WHERE key_hash = $1 AND revoked_at IS NULL`,
		HashKey(plaintext),
	).Scan(&k.ID, &k.Name, &k.Prefix, &k.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return Key{}, ErrKeyNotFound
	}
	if err != nil {
		return Key{}, fmt.Errorf("store: lookup key: %w", err)
	}
	return k, nil
}

// RevokeKey marks a key unusable. Idempotent.
func (s *Store) RevokeKey(ctx context.Context, id int64) error {
	if _, err := s.pool.Exec(ctx, `UPDATE api_keys SET revoked_at = now() WHERE id = $1 AND revoked_at IS NULL`, id); err != nil {
		return fmt.Errorf("store: revoke key: %w", err)
	}
	return nil
}

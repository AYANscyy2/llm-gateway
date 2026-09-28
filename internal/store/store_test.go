//go:build integration

package store

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"llmgw/internal/usage"
)

// databaseURL returns LLMGW_TEST_DATABASE_URL or fails the test: with the
// integration tag set, a missing database is a broken setup, not a skip.
func databaseURL(t *testing.T) string {
	t.Helper()
	url := os.Getenv("LLMGW_TEST_DATABASE_URL")
	if url == "" {
		t.Fatal("LLMGW_TEST_DATABASE_URL is not set; run via scripts/integration.sh")
	}
	return url
}

// testStore connects, resets the schema, and migrates.
func testStore(t *testing.T) *Store {
	t.Helper()
	url := databaseURL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	s, err := Open(ctx, url, 4)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	if _, err := s.pool.Exec(ctx, `DROP TABLE IF EXISTS cache_payloads, cache_entries, usage_events, api_keys, schema_migrations`); err != nil {
		t.Fatal(err)
	}
	if err := s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	return s
}

func TestOpenBadURL(t *testing.T) {
	databaseURL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if _, err := Open(ctx, "postgres://nobody:x@127.0.0.1:1/nope", 1); err == nil {
		t.Fatal("expected connection error")
	}
}

func TestMigrateIdempotentAndConcurrent(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	if err := s.Migrate(ctx); err != nil {
		t.Fatalf("second migrate: %v", err)
	}
	var wg sync.WaitGroup
	errs := make(chan error, 4)
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- s.Migrate(ctx)
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Errorf("concurrent migrate: %v", err)
		}
	}
	files, err := listMigrations()
	if err != nil {
		t.Fatal(err)
	}
	var n int
	if err := s.pool.QueryRow(ctx, `SELECT count(*) FROM schema_migrations`).Scan(&n); err != nil || n != len(files) {
		t.Fatalf("schema_migrations rows = %d, err %v, want %d (one per embedded file)", n, err, len(files))
	}
}

func TestKeys(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()

	plain, k, err := s.CreateKey(ctx, "test", KeyLimits{})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(plain, KeyPrefix) || len(plain) < 40 {
		t.Errorf("plaintext %q looks wrong", plain)
	}
	if k.ID == 0 || k.Name != "test" || !strings.HasPrefix(plain, k.Prefix) {
		t.Errorf("key = %+v", k)
	}

	var stored string
	if err := s.pool.QueryRow(ctx, `SELECT key_hash FROM api_keys WHERE id = $1`, k.ID).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if stored == plain || stored != HashKey(plain) {
		t.Errorf("stored hash %q is not sha256(plaintext)", stored)
	}

	got, err := s.LookupKey(ctx, plain)
	if err != nil || got.ID != k.ID {
		t.Fatalf("lookup = %+v, %v", got, err)
	}
	if got.RPM != nil || got.TPM != nil {
		t.Errorf("limits should be nil (config default), got %+v", got.KeyLimits)
	}
	if _, err := s.LookupKey(ctx, plain+"x"); !errors.Is(err, ErrKeyNotFound) {
		t.Errorf("wrong key err = %v", err)
	}
	if err := s.RevokeKey(ctx, k.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.LookupKey(ctx, plain); !errors.Is(err, ErrKeyNotFound) {
		t.Errorf("revoked key err = %v", err)
	}
}

func TestKeyLimits(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	rpm, tpm := 5, 5000
	plain, _, err := s.CreateKey(ctx, "limited", KeyLimits{RPM: &rpm, TPM: &tpm})
	if err != nil {
		t.Fatal(err)
	}
	got, err := s.LookupKey(ctx, plain)
	if err != nil || got.RPM == nil || got.TPM == nil || *got.RPM != 5 || *got.TPM != 5000 {
		t.Fatalf("lookup = %+v, %v", got.KeyLimits, err)
	}
	// A change in the table is visible on the next lookup: no cache.
	if _, err := s.pool.Exec(ctx, `UPDATE api_keys SET rpm_limit = 9, tpm_limit = NULL WHERE id = $1`, got.ID); err != nil {
		t.Fatal(err)
	}
	got, err = s.LookupKey(ctx, plain)
	if err != nil || got.RPM == nil || *got.RPM != 9 || got.TPM != nil {
		t.Fatalf("after update = %+v, %v", got.KeyLimits, err)
	}
	zero := 0
	if _, _, err := s.CreateKey(ctx, "bad", KeyLimits{RPM: &zero}); err == nil {
		t.Fatal("rpm_limit = 0 must violate the CHECK constraint")
	}
}

func TestRecordUsage(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	_, k, err := s.CreateKey(ctx, "u", KeyLimits{})
	if err != nil {
		t.Fatal(err)
	}
	ttft := 42
	ev := usage.Event{
		RequestID: "rid", APIKeyID: k.ID, Model: "gpt-test", UpstreamModel: "claude", Provider: "mock",
		Stream: true, Status: usage.StatusCompleted, FinishReason: "stop",
		PromptTokens: 5, CompletionTokens: 7, Source: usage.SourceProvider, LatencyMS: 123, TTFTMS: &ttft,
		Attempts: []usage.Attempt{
			{Provider: "other", UpstreamModel: "claude", Outcome: "status_503", Status: 503, LatencyMS: 10},
			{Provider: "mock", UpstreamModel: "claude", Outcome: "ok", Status: 200, LatencyMS: 100},
		},
	}
	if err := s.RecordUsage(ctx, ev); err != nil {
		t.Fatal(err)
	}
	// Without finish reason / ttft (error case) the nullable columns are NULL.
	if err := s.RecordUsage(ctx, usage.Event{
		RequestID: "rid2", APIKeyID: k.ID, Model: "m", UpstreamModel: "u", Provider: "p",
		Status: usage.StatusError, Source: usage.SourceEstimated, LatencyMS: 1,
	}); err != nil {
		t.Fatal(err)
	}

	var got usage.Event
	var finish *string
	var status, source string
	err = s.pool.QueryRow(ctx, `SELECT request_id, api_key_id, model, upstream_model, provider, stream, status, finish_reason,
		prompt_tokens, completion_tokens, usage_source, latency_ms, ttft_ms FROM usage_events WHERE request_id = 'rid'`).
		Scan(&got.RequestID, &got.APIKeyID, &got.Model, &got.UpstreamModel, &got.Provider, &got.Stream, &status, &finish,
			&got.PromptTokens, &got.CompletionTokens, &source, &got.LatencyMS, &got.TTFTMS)
	if err != nil {
		t.Fatal(err)
	}
	got.Status, got.Source, got.FinishReason = usage.Status(status), usage.Source(source), *finish
	if *got.TTFTMS != ttft {
		t.Errorf("ttft = %v", got.TTFTMS)
	}
	got.TTFTMS = ev.TTFTMS
	var attempts int
	var log []byte
	if err := s.pool.QueryRow(ctx, `SELECT attempts, attempt_log FROM usage_events WHERE request_id = 'rid'`).Scan(&attempts, &log); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(log, &got.Attempts); err != nil {
		t.Fatalf("attempt_log %s: %v", log, err)
	}
	if attempts != 2 || !reflect.DeepEqual(got, ev) {
		t.Errorf("round trip (attempts=%d)\n got %+v\nwant %+v", attempts, got, ev)
	}
	var nullFinish *string
	var nullTTFT *int
	var nullLog *string
	if err := s.pool.QueryRow(ctx, `SELECT finish_reason, ttft_ms, attempt_log, attempts FROM usage_events WHERE request_id = 'rid2'`).Scan(&nullFinish, &nullTTFT, &nullLog, &attempts); err != nil {
		t.Fatal(err)
	}
	if nullFinish != nil || nullTTFT != nil || nullLog != nil || attempts != 0 {
		t.Errorf("expected NULLs and attempts=0, got %v %v %v %d", nullFinish, nullTTFT, nullLog, attempts)
	}
	if err := s.RecordUsage(ctx, usage.Event{RequestID: "bad", APIKeyID: k.ID, Status: "weird", Source: usage.SourceProvider}); err == nil {
		t.Error("CHECK constraint should reject unknown status")
	}
}

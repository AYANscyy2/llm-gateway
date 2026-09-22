//go:build integration

package gateway_test

import (
	"context"
	"log/slog"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"llmgw/internal/mockprovider"
	"llmgw/internal/ratelimit"
	"llmgw/internal/store"
	"llmgw/internal/testutil"
)

// TestRateLimitIntegration drives a burst through the real auth → limit →
// upstream path with keys and usage rows in Postgres: per-key limits come
// from api_keys, and every outcome leaves the row it should.
func TestRateLimitIntegration(t *testing.T) {
	testutil.NoLeaks(t)
	url := os.Getenv("LLMGW_TEST_DATABASE_URL")
	if url == "" {
		t.Fatal("LLMGW_TEST_DATABASE_URL is not set; run via scripts/integration.sh")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	st, err := store.Open(ctx, url, 4)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	rpm := 2
	plain, key, err := st.CreateKey(ctx, "ratelimit-integration", store.KeyLimits{RPM: &rpm})
	if err != nil {
		t.Fatal(err)
	}

	mock := httptest.NewServer(mockprovider.New(mockprovider.Options{}).Handler())
	t.Cleanup(mock.Close)
	clk := newFakeClock()
	limiter := ratelimit.New(ratelimit.Options{Now: clk.now})
	gw := newGatewayFull(t, mock.URL, "k", 2*time.Second, slog.New(slog.DiscardHandler), st, st, limiter, &fakeSleeper{}, "defaults:\n  rpm: 100\n  tpm: 100000\n")
	srv := httptest.NewServer(gw.Handler())
	t.Cleanup(srv.Close)
	h := &harness{gw: srv}

	for i := 1; i <= 3; i++ {
		resp, raw := h.postAs(t, plain, okReq)
		rl := readRL(resp.Header)
		if rl.limitReq != "2" || rl.limitTok != "100000" {
			t.Errorf("request %d: limits from api_keys/config not applied: %+v", i, rl)
		}
		if i < 3 {
			if resp.StatusCode != 200 || rl.remReq != itoa(2-i) {
				t.Fatalf("request %d: status %d headers %+v: %s", i, resp.StatusCode, rl, raw)
			}
			continue
		}
		assertRateLimitError(t, resp, raw, "30") // 2/min → one per 30s
		if rl.remReq != "0" || rl.resetReq != "1m0s" {
			t.Errorf("429 headers = %+v", rl)
		}
	}

	// Rows: completed, completed, rate_limited — written synchronously
	// before the response returned, so no waiting.
	conn, err := pgx.Connect(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	rows, err := conn.Query(ctx, `SELECT status, prompt_tokens, completion_tokens, usage_source FROM usage_events WHERE api_key_id = $1 ORDER BY id`, key.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var got []string
	for rows.Next() {
		var status, source string
		var p, c int
		if err := rows.Scan(&status, &p, &c, &source); err != nil {
			t.Fatal(err)
		}
		if status == "rate_limited" && (p != 0 || c != 0) {
			t.Errorf("rate_limited row has tokens %d/%d", p, c)
		}
		got = append(got, status+"/"+source)
	}
	want := []string{"completed/provider", "completed/provider", "rate_limited/estimated"}
	if len(got) != len(want) {
		t.Fatalf("rows = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("row %d = %s, want %s", i, got[i], want[i])
		}
	}

	// Limits are read on every request: an UPDATE is visible immediately.
	if _, err := conn.Exec(ctx, `UPDATE api_keys SET rpm_limit = 50 WHERE id = $1`, key.ID); err != nil {
		t.Fatal(err)
	}
	clk.advance(time.Minute)
	resp, raw := h.postAs(t, plain, okReq)
	if resp.StatusCode != 200 || readRL(resp.Header).limitReq != "50" {
		t.Fatalf("after limit change: %d %+v %s", resp.StatusCode, readRL(resp.Header), raw)
	}
}

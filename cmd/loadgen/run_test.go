package main

import (
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"llmgw/internal/mockprovider"
	"llmgw/internal/testutil"
)

// TestRunEndToEnd drives the real mock provider through the real scenario
// wiring at a tiny duration: mock defaults installed, schedule kept, result
// file written and well formed. This is what `scripts/bench.sh --smoke`
// checks before a long run is worth starting.
func TestRunEndToEnd(t *testing.T) {
	testutil.NoLeaks(t)
	srv := httptest.NewServer(mockprovider.Handler())
	defer srv.Close()
	dir := t.TempDir()

	err := run([]string{"run",
		"-scenario", "direct-json", "-mock", srv.URL, "-gateway", srv.URL,
		"-duration", "300ms", "-warmup", "100ms", "-reps", "2", "-rate", "50",
		"-out", dir, "-label", "gateway_cpus=0,1,2,3", "-label", "note=test",
		// A real run holds a 1ms schedule on pinned cores; a test sharing a
		// machine with the race detector does not, and that is not what
		// these assertions are about.
		"-max-lag", "50ms",
	})
	if err != nil {
		t.Fatal(err)
	}
	var res result
	b, err := os.ReadFile(filepath.Join(dir, "direct-json.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &res); err != nil {
		t.Fatal(err)
	}
	if !res.Valid {
		t.Errorf("run marked invalid: %v", res.Invalid)
	}
	if len(res.Runs) != 2 {
		t.Fatalf("got %d repetitions, want 2", len(res.Runs))
	}
	for _, r := range res.Runs {
		if r.Errors != 0 {
			t.Errorf("run %d had %d errors: %v", r.Index, r.Errors, r.ErrorSample)
		}
		if r.Requests < 10 {
			t.Errorf("run %d: %d requests, want ~15 (300ms at 50rps)", r.Index, r.Requests)
		}
		if r.Statuses["200"] != r.Requests {
			t.Errorf("run %d statuses = %v", r.Index, r.Statuses)
		}
	}
	// The mock defaults must have been installed: 25ms of latency shows up
	// in every sample, which is also the proof the harness can set upstream
	// behaviour it cannot send as a request header.
	if got := res.Latency.Median.P50US; got < 20_000 {
		t.Errorf("p50 = %s, want >= 25ms from the mock's configured latency", us(got))
	}
	if res.Env.GoVersion == "" || res.Env.CPUs == 0 {
		t.Errorf("environment not captured: %+v", res.Env)
	}
	// A cpuset contains commas; a comma-separated -labels flag used to cut
	// this in half, which is why labels are a repeatable flag.
	if res.Labels["gateway_cpus"] != "0,1,2,3" || res.Labels["note"] != "test" {
		t.Errorf("labels = %v", res.Labels)
	}
	if res.Params.Rate != 50 || res.Params.Repetitions != 2 || res.Params.Target != "mock" {
		t.Errorf("params = %+v", res.Params)
	}
	if !strings.Contains(res.Params.Workload, "unique") {
		t.Errorf("workload not described: %q", res.Params.Workload)
	}
}

func TestRunStreamEndToEnd(t *testing.T) {
	testutil.NoLeaks(t)
	srv := httptest.NewServer(mockprovider.Handler())
	defer srv.Close()
	dir := t.TempDir()

	if err := run([]string{"run",
		"-scenario", "direct-stream", "-mock", srv.URL, "-gateway", srv.URL,
		"-duration", "300ms", "-warmup", "100ms", "-reps", "1", "-rate", "20", "-out", dir, "-max-lag", "50ms",
	}); err != nil {
		t.Fatal(err)
	}
	var res result
	if err := readJSON(filepath.Join(dir, "direct-stream.json"), &res); err != nil {
		t.Fatal(err)
	}
	if !res.Valid {
		t.Errorf("invalid: %v", res.Invalid)
	}
	if res.TTFT == nil || res.InterChunk == nil || res.TTLB == nil {
		t.Fatalf("streaming scenario must report TTFT, inter-chunk and TTLB: %+v", res)
	}
	// The mock's TTFT is 25ms and its inter-chunk delay 5ms; the measured
	// numbers must reflect the configured shape, not the total.
	if res.TTFT.Median.P50US < 20_000 {
		t.Errorf("TTFT p50 = %s, want ~25ms", us(res.TTFT.Median.P50US))
	}
	if g := res.InterChunk.Median.P50US; g < 2_000 || g > 20_000 {
		t.Errorf("inter-chunk p50 = %s, want ~5ms", us(g))
	}
	if res.TTLB.Median.P50US <= res.TTFT.Median.P50US {
		t.Error("TTLB must exceed TTFT")
	}
}

func TestRunRejectsUnknownScenario(t *testing.T) {
	err := run([]string{"run", "-scenario", "nope"})
	if err == nil || !strings.Contains(err.Error(), "unknown scenario") {
		t.Fatalf("err = %v", err)
	}
}

func TestRunRequiresKeysForGateway(t *testing.T) {
	err := run([]string{"run", "-scenario", "gw-json", "-duration", "10ms"})
	if err == nil || !strings.Contains(err.Error(), "-keys") {
		t.Fatalf("err = %v, want a complaint about missing keys", err)
	}
}

func TestScenarioRegistryIsConsistent(t *testing.T) {
	for name, sc := range scenarios() {
		if sc.Name != name {
			t.Errorf("registry key %q holds scenario %q", name, sc.Name)
		}
		if sc.Desc == "" || sc.Workload == nil || sc.Model == "" {
			t.Errorf("%s: incomplete scenario %+v", name, sc)
		}
		if sc.Target != "gateway" && sc.Target != "mock" {
			t.Errorf("%s: target %q", name, sc.Target)
		}
		if modeOf(sc) == "open" && sc.Rate <= 0 {
			t.Errorf("%s: open-loop scenario needs a rate", name)
		}
		if modeOf(sc) == "closed" && sc.Workers <= 0 {
			t.Errorf("%s: closed-loop scenario needs workers", name)
		}
		if sc.MaxTokens <= 0 {
			t.Errorf("%s: max_tokens must be set so the limiter reserves a known amount", name)
		}
		// Every cache-hit scenario must prime, or its first seconds measure
		// the miss path it is meant to be compared against.
		if strings.Contains(name, "-hit") && sc.Prime == "" {
			t.Errorf("%s: a hit scenario must prime the cache", name)
		}
		if _, err := time.ParseDuration(firstOr(sc.MockDefaults[upstreamModel]["X-Mock-Latency"], "0s")); err != nil {
			t.Errorf("%s: mock latency default is not a duration: %v", name, err)
		}
	}
}

func firstOr(s, def string) string {
	if s == "" {
		return def
	}
	return s
}

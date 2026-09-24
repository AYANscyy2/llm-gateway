package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func fixtureResult(name string, p50, p99 int64) *result {
	r := &result{
		Scenario: name, Description: name + " description", StartedAt: time.Now(), Valid: true,
		Env:    env{GitSHA: "abcdef0123456789", CPUModel: "Test CPU", CPUs: 12, GoVersion: "go1.26", LoadgenCPUs: "6-11"},
		Params: params{Target: "gateway", Rate: 200, Workload: "unique: no prompt repeats"},
		Latency: Spread{Runs: 3,
			Median: Summary{Count: 100, P50US: p50, P95US: p99 - 100, P99US: p99, MaxUS: p99 + 500},
			Min:    Summary{P99US: p99 - 200}, Max: Summary{P99US: p99 + 200}},
	}
	return r
}

func writeResults(t *testing.T, rs map[string]*result) string {
	t.Helper()
	dir := t.TempDir()
	for name, r := range rs {
		if err := writeJSON(filepath.Join(dir, name+".json"), r); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestRenderTables(t *testing.T) {
	gw := fixtureResult("gw-json", 26000, 31000)
	base := fixtureResult("direct-json", 25500, 30000)
	base.Params.Target = "mock"
	gw.Internal = &internalSummary{
		Source: "gateway.log", Requests: 1000,
		Overhead: Summary{P50US: 420, P95US: 900, P99US: 1500, MaxUS: 9000},
		Upstream: Summary{P50US: 25100}, UsageWrite: Summary{P50US: 210},
	}
	dir := writeResults(t, map[string]*result{"gw-json": gw, "direct-json": base})

	out := filepath.Join(dir, "RESULTS.md")
	if err := run([]string{"render", "-dir", dir, "-out", out}); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	md := string(b)
	for _, want := range []string{
		"# Benchmark results",
		"`abcdef012345`",
		"Test CPU",
		"Non-streaming added latency",
		"added (difference of percentiles)",
		"Gateway-side overhead (paired, per request)",
		// The methodology has to travel with the numbers, not sit in a
		// separate document nobody opens next to the table.
		"coordinated",
		"mock",
	} {
		if !strings.Contains(strings.ToLower(md), strings.ToLower(want)) {
			t.Errorf("rendered markdown is missing %q", want)
		}
	}
	// Added latency is a subtraction of the two medians: 26000-25500 = 500µs.
	if !strings.Contains(md, "500µs") {
		t.Errorf("added p50 not rendered as 500µs:\n%s", md)
	}
	// And the paired overhead is reported separately, as a different claim.
	if !strings.Contains(md, "1.5ms") {
		t.Errorf("internal p99 (1500µs) not rendered:\n%s", md)
	}
}

func TestRenderMarksInvalidRuns(t *testing.T) {
	bad := fixtureResult("gw-json", 26000, 31000)
	bad.Valid = false
	bad.Invalid = []string{"run 1: scheduling lag p99 4000us exceeds 1000us"}
	dir := writeResults(t, map[string]*result{"gw-json": bad})
	out := filepath.Join(dir, "RESULTS.md")
	if err := run([]string{"render", "-dir", dir, "-out", out}); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(out)
	md := string(b)
	if !strings.Contains(md, "Invalid runs") || !strings.Contains(md, "scheduling lag") {
		t.Errorf("an invalid run must be reported, not dropped:\n%s", md)
	}
}

func TestRenderIsDeterministic(t *testing.T) {
	dir := writeResults(t, map[string]*result{
		"gw-json":     fixtureResult("gw-json", 26000, 31000),
		"direct-json": fixtureResult("direct-json", 25500, 30000),
		"cache-miss":  fixtureResult("cache-miss", 48000, 60000),
	})
	first := filepath.Join(dir, "a.md")
	second := filepath.Join(dir, "b.md")
	// The second render reads the first render's own directory, so the
	// glob must ignore non-JSON files too.
	if err := run([]string{"render", "-dir", dir, "-out", first}); err != nil {
		t.Fatal(err)
	}
	if err := run([]string{"render", "-dir", dir, "-out", second}); err != nil {
		t.Fatal(err)
	}
	a, _ := os.ReadFile(first)
	b, _ := os.ReadFile(second)
	if string(a) != string(b) {
		t.Error("render is not deterministic; a committed table would churn between runs")
	}
}

func TestRenderEmptyDir(t *testing.T) {
	if err := run([]string{"render", "-dir", t.TempDir()}); err == nil {
		t.Fatal("want an error when there is nothing to render")
	}
}

func TestUsFormatting(t *testing.T) {
	tests := []struct {
		in   int64
		want string
	}{{0, "0µs"}, {999, "999µs"}, {1000, "1.0ms"}, {31500, "31.5ms"}, {-500, "-500µs"}}
	for _, tt := range tests {
		if got := us(tt.in); got != tt.want {
			t.Errorf("us(%d) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

// TestRenderShowsCacheBypass: a cache scenario that bypassed most of its
// requests did not measure the tier it is named after, and the table has to
// say so next to the latency.
func TestRenderShowsCacheBypass(t *testing.T) {
	r := fixtureResult("cache-semantic-hit", 400000, 700000)
	r.Runs = []runReport{{
		Index: 1, Requests: 100, Valid: true,
		CacheResults: map[string]int{"semantic-hit": 10, "bypass": 90},
	}}
	dir := writeResults(t, map[string]*result{"cache-semantic-hit": r})
	out := filepath.Join(dir, "RESULTS.md")
	if err := run([]string{"render", "-dir", dir, "-out", out}); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(out)
	if !strings.Contains(string(b), "90%") {
		t.Errorf("bypass share not rendered:\n%s", b)
	}
}

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// writeFixture builds a result with one measurement window and a log file
// with bench lines inside and outside it.
func writeFixture(t *testing.T) (resultPath, logPath string, start time.Time) {
	t.Helper()
	dir := t.TempDir()
	start = time.Date(2026, 9, 22, 12, 0, 0, 0, time.UTC)
	res := result{
		Scenario: "gw-json", Params: params{Target: "gateway"},
		Runs: []runReport{{
			Index: 1, MeasureStart: start, MeasureEnd: start.Add(time.Minute),
		}},
	}
	resultPath = filepath.Join(dir, "gw-json.json")
	if err := writeJSON(resultPath, &res); err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	line := func(at time.Time, overhead, upstream, usage int) {
		fmt.Fprintf(&b, `{"time":%q,"level":"INFO","msg":"bench","stream":false,"total_us":%d,"upstream_us":%d,"overhead_us":%d,"usage_write_us":%d}`+"\n",
			at.Format(time.RFC3339Nano), overhead+upstream, upstream, overhead, usage)
	}
	// Warmup line: before the window, must be excluded.
	line(start.Add(-5*time.Second), 9999, 25000, 500)
	for i := range 100 {
		line(start.Add(time.Duration(i)*time.Millisecond), 100+i, 25000, 40)
	}
	// After the window: another scenario's traffic.
	line(start.Add(2*time.Minute), 8888, 25000, 500)
	// Noise the parser must survive: a non-bench line and a compose prefix.
	b.WriteString(`{"time":"2026-09-22T12:00:00Z","level":"INFO","msg":"listening","addr":":8080"}` + "\n")
	b.WriteString("gateway-1  | not json at all\n")
	logPath = filepath.Join(dir, "gateway.log")
	if err := os.WriteFile(logPath, []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	return resultPath, logPath, start
}

func TestAnalyzeMergesOnlyTheMeasurementWindow(t *testing.T) {
	resultPath, logPath, _ := writeFixture(t)
	if err := run([]string{"analyze", "-result", resultPath, "-log", logPath}); err != nil {
		t.Fatal(err)
	}
	var res result
	if err := readJSON(resultPath, &res); err != nil {
		t.Fatal(err)
	}
	if res.Internal == nil {
		t.Fatal("internal summary not merged")
	}
	in := res.Internal
	if in.Requests != 100 {
		t.Errorf("Requests = %d, want 100 (warmup and later traffic excluded)", in.Requests)
	}
	// Overhead ran 100..199µs; the excluded lines were ~9ms, so a leak
	// would show up immediately in the max.
	if in.Overhead.MinUS != 100 || in.Overhead.MaxUS != 199 {
		t.Errorf("overhead range = %d..%d, want 100..199", in.Overhead.MinUS, in.Overhead.MaxUS)
	}
	if in.Upstream.P50US != 25000 {
		t.Errorf("upstream p50 = %d, want 25000", in.Upstream.P50US)
	}
	if in.UsageWrite.P50US != 40 {
		t.Errorf("usage write p50 = %d, want 40", in.UsageWrite.P50US)
	}
	if in.TTFT != nil {
		t.Errorf("non-streaming fixture reported TTFT: %+v", in.TTFT)
	}
	if in.Source != logPath {
		t.Errorf("Source = %q", in.Source)
	}
}

func TestAnalyzeFailsWhenNothingMatches(t *testing.T) {
	resultPath, _, _ := writeFixture(t)
	empty := filepath.Join(t.TempDir(), "empty.log")
	if err := os.WriteFile(empty, []byte("{\"msg\":\"listening\"}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	err := run([]string{"analyze", "-result", resultPath, "-log", empty})
	if err == nil || !strings.Contains(err.Error(), "LLMGW_BENCH_METRICS") {
		t.Fatalf("err = %v, want a hint that the gateway was not in bench mode", err)
	}
}

// A direct-to-mock arm never touches the gateway, so there is nothing to
// merge and that is not an error: the driver script runs analyze over every
// result it produced.
func TestAnalyzeSkipsMockTargets(t *testing.T) {
	resultPath, logPath, _ := writeFixture(t)
	var res result
	if err := readJSON(resultPath, &res); err != nil {
		t.Fatal(err)
	}
	res.Params.Target = "mock"
	if err := writeJSON(resultPath, &res); err != nil {
		t.Fatal(err)
	}
	if err := run([]string{"analyze", "-result", resultPath, "-log", logPath}); err != nil {
		t.Fatalf("analyze on a mock-target result: %v", err)
	}
	var after result
	if err := readJSON(resultPath, &after); err != nil {
		t.Fatal(err)
	}
	if after.Internal != nil {
		t.Error("a mock-target result must not gain gateway timings")
	}
}

func TestAnalyzeRequiresBothFlags(t *testing.T) {
	if err := run([]string{"analyze", "-result", "x.json"}); err == nil {
		t.Fatal("want an error when -log is missing")
	}
}

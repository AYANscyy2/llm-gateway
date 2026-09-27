// Command loadgen is the Phase 7 benchmark harness: an open-loop HTTP load
// generator that understands this gateway's streaming, cache and failover
// paths, plus the two commands that turn its output into committed results.
//
//	loadgen run     -scenario NAME ...   run one scenario, write results/NAME.json
//	loadgen analyze -result F -log L     merge the gateway's own timings into F
//	loadgen render  -dir results         render results/*.json to markdown
//
// Why not vegeta or k6: the three things that have to be measured here are
// streaming TTFT parsed out of SSE, cache behaviour under a correlated
// prompt workload (Zipf repeats plus this project's mock @group/@dist
// near-duplicates), and the gateway's own per-request overhead joined to the
// client-side sample. vegeta would be a dependency that still needs custom
// code for all three, and k6 is a JavaScript runtime, which is an
// environment dependency in a phase whose whole point is that the numbers
// can be reproduced from what is committed here.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "loadgen:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: loadgen run|analyze|render [flags]")
	}
	switch args[0] {
	case "run":
		return cmdRun(args[1:])
	case "analyze":
		return cmdAnalyze(args[1:])
	case "render":
		return cmdRender(args[1:])
	case "list":
		for name, sc := range scenarios() {
			fmt.Printf("%-20s %s\n", name, sc.Desc)
		}
		return nil
	default:
		return fmt.Errorf("unknown command %q (want run | analyze | render | list)", args[0])
	}
}

func cmdRun(args []string) error {
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	name := fs.String("scenario", "", "scenario name (see `loadgen list`)")
	gatewayURL := fs.String("gateway", "http://localhost:8080", "gateway base URL")
	mockURL := fs.String("mock", "http://localhost:9090", "mock provider base URL")
	mockAdmin := fs.String("mock-admin", "", "mock admin base URL (default: -mock)")
	keysCSV := fs.String("keys", "", "comma-separated API keys")
	keysFile := fs.String("keys-file", "", "file with one API key per line")
	duration := fs.Duration("duration", 60*time.Second, "measured window per repetition")
	warmup := fs.Duration("warmup", 10*time.Second, "discarded window before each measurement")
	reps := fs.Int("reps", 3, "repetitions")
	rate := fs.Float64("rate", 0, "override the scenario's arrival rate (req/s)")
	workers := fs.Int("workers", 0, "override the scenario's closed-loop worker count")
	timeout := fs.Duration("timeout", 30*time.Second, "per-request context deadline")
	maxInflight := fs.Int("max-inflight", 5000, "in-flight guard; reaching it invalidates the run")
	// 2ms: the generator holds tens of microseconds on an idle pinned core,
	// but a streaming scenario keeps tens of requests in flight on three
	// cores, and the guard is meant to catch a generator that has actually
	// fallen behind, not normal jitter. The lag is reported either way, so
	// a reader can see how much of a latency figure was the generator's.
	maxLag := fs.Duration("max-lag", 2*time.Millisecond, "scheduling lag p99 above which the run is invalid")
	outDir := fs.String("out", "results", "directory for the results JSON")
	suffix := fs.String("suffix", "", "appended to the result file name (sweep steps)")
	// Repeatable rather than comma-separated: the values recorded here are
	// mostly cpusets ("0,1,2,3"), which a comma split would cut in half.
	var labels labelFlags
	fs.Var(&labels, "label", "k=v recorded with the result; repeat for several")
	if err := fs.Parse(args); err != nil {
		return err
	}
	all := scenarios()
	sc, ok := all[*name]
	if !ok {
		return fmt.Errorf("unknown scenario %q (see `loadgen list`)", *name)
	}
	if *rate > 0 {
		sc.Rate = *rate
	}
	if *workers > 0 {
		sc.Workers = *workers
	}
	if *mockAdmin == "" {
		*mockAdmin = *mockURL
	}
	keys, err := loadKeys(*keysCSV, *keysFile)
	if err != nil {
		return err
	}
	if sc.Target == "gateway" && len(keys) == 0 {
		return errors.New("-keys or -keys-file is required for gateway scenarios")
	}
	if len(keys) == 0 {
		keys = []string{"mock-key"} // the mock only checks that a bearer exists
	}
	if sc.Keys > 0 && sc.Keys < len(keys) {
		keys = keys[:sc.Keys]
	}

	// Ctrl-C stops the run rather than killing it mid-write, so a partial
	// run still produces a file marked invalid.
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	if err := installDefaults(ctx, *mockAdmin, sc.MockDefaults); err != nil {
		return err
	}

	url := *gatewayURL
	if sc.Target == "mock" {
		url = *mockURL
	}
	c := newClient(url, *timeout, *maxInflight)
	defer c.closeIdle()

	res := &result{
		Scenario: sc.Name, Description: sc.Desc, StartedAt: time.Now(), Env: captureEnv(),
		Labels: labels.m,
		Params: params{
			Target: sc.Target, URL: url, Model: sc.Model, Mode: modeOf(sc), Rate: sc.Rate, Workers: sc.Workers,
			Stream: sc.Stream, MaxTokens: sc.MaxTokens, PromptChars: benchPrompt, Keys: len(keys),
			Warmup: warmup.String(), Duration: duration.String(), Repetitions: *reps,
			Workload: sc.Workload(1).describe(), MockDefaults: flattenDefaults(sc.MockDefaults), MaxInflight: *maxInflight,
		},
	}

	var runs []runReport
	for i := 1; i <= *reps; i++ {
		if ctx.Err() != nil {
			res.Invalid = append(res.Invalid, "interrupted before repetition "+itoa(i))
			break
		}
		w := sc.Workload(i)
		base := chatRequest{Model: sc.Model, MaxTokens: sc.MaxTokens, Stream: sc.Stream}
		if sc.Stream {
			base.StreamOptions = &struct {
				IncludeUsage bool `json:"include_usage"`
			}{IncludeUsage: true}
		}
		if sc.Prime != "" {
			if err := primeCache(ctx, c, keys[0], base, sc.Prime, w); err != nil {
				return fmt.Errorf("scenario %s: %w", sc.Name, err)
			}
		}
		issue := func(ctx context.Context, intended time.Time, i int) sample {
			r := base
			r.Messages = []chatMessage{{Role: "user", Content: padTo(w.prompt(i), benchPrompt)}}
			return c.do(ctx, intended, keys[i%len(keys)], r)
		}
		fmt.Fprintf(os.Stderr, "loadgen: %s run %d/%d (%s warmup + %s)\n", sc.Name, i, *reps, *warmup, *duration)
		var raw runResult
		if modeOf(sc) == "closed" {
			raw = runClosed(ctx, closedLoopConfig{Workers: sc.Workers, Warmup: *warmup, Duration: *duration}, issue)
		} else {
			raw = runOpen(ctx, openLoopConfig{Rate: sc.Rate, Warmup: *warmup, Duration: *duration, MaxInflight: *maxInflight}, issue)
		}
		r, bad := summarizeRun(i, raw, w, sc.Stream, maxLag.Microseconds())
		runs = append(runs, r)
		for _, b := range bad {
			res.Invalid = append(res.Invalid, "run "+itoa(i)+": "+b)
		}
		if r.Errors > 0 && sc.Name != "failover-503" {
			res.Invalid = append(res.Invalid, "run "+itoa(i)+": "+itoa(r.Errors)+" failed requests, e.g. "+strings.Join(r.ErrorSample, "; "))
		}
	}
	res.aggregate(runs, sc.Stream)

	if err := os.MkdirAll(*outDir, 0o755); err != nil {
		return err
	}
	path := filepath.Join(*outDir, sc.Name+*suffix+".json")
	if err := writeJSON(path, res); err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "loadgen: wrote %s (valid=%v, p50=%s p99=%s)\n", path, res.Valid,
		us(res.Latency.Median.P50US), us(res.Latency.Median.P99US))
	return nil
}

func modeOf(sc scenario) string {
	if sc.Mode == "closed" {
		return "closed"
	}
	return "open"
}

func flattenDefaults(defs map[string]map[string]string) map[string]string {
	if len(defs) == 0 {
		return nil
	}
	out := map[string]string{}
	for model, hdrs := range defs {
		for k, v := range hdrs {
			out[model+" "+k] = v
		}
	}
	return out
}

// labelFlags collects repeated -label k=v flags. flag.Value is the stdlib
// hook for a flag that may appear more than once: Set is called per
// occurrence, so the values accumulate instead of overwriting.
type labelFlags struct{ m map[string]string }

func (l *labelFlags) String() string {
	return strings.Join(sortedKeys(l.m), ",")
}

func (l *labelFlags) Set(v string) error {
	k, val, ok := strings.Cut(v, "=")
	if !ok {
		return fmt.Errorf("label %q is not k=v", v)
	}
	if l.m == nil {
		l.m = map[string]string{}
	}
	l.m[strings.TrimSpace(k)] = strings.TrimSpace(val)
	return nil
}

func loadKeys(csv, file string) ([]string, error) {
	var keys []string
	add := func(s string) {
		if s = strings.TrimSpace(s); s != "" {
			keys = append(keys, s)
		}
	}
	for _, k := range strings.Split(csv, ",") {
		add(k)
	}
	if file != "" {
		b, err := os.ReadFile(file)
		if err != nil {
			return nil, err
		}
		for _, line := range strings.Split(string(b), "\n") {
			add(line)
		}
	}
	return keys, nil
}

func writeJSON(path string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(b, '\n'), 0o644)
}

func readJSON(path string, v any) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}

// us formats microseconds for humans: ms with one decimal above 1ms.
func us(v int64) string {
	if v >= 1000 {
		return fmt.Sprintf("%.1fms", float64(v)/1000)
	}
	return fmt.Sprintf("%dµs", v)
}

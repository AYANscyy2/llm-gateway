package main

import (
	"strconv"

	"os"
	"os/exec"
	"runtime"
	"slices"
	"strings"
	"time"
)

// result is one scenario's committed artifact. Everything the README will
// claim has to be reconstructable from this file alone, which is why the
// environment and the parameters are recorded next to the numbers.
type result struct {
	Scenario    string            `json:"scenario"`
	Description string            `json:"description"`
	StartedAt   time.Time         `json:"started_at"`
	Env         env               `json:"env"`
	Params      params            `json:"params"`
	Runs        []runReport       `json:"runs"`
	Latency     Spread            `json:"latency"`
	TTFT        *Spread           `json:"ttft,omitempty"`
	InterChunk  *Spread           `json:"inter_chunk,omitempty"`
	TTLB        *Spread           `json:"ttlb,omitempty"`
	Lag         Spread            `json:"scheduling_lag"`
	Internal    *internalSummary  `json:"internal,omitempty"`
	Valid       bool              `json:"valid"`
	Invalid     []string          `json:"invalid_reasons,omitempty"`
	Labels      map[string]string `json:"labels,omitempty"`

	// label is the result file's base name, used for display only: two
	// sweep steps are the same scenario and must not render as one row.
	label string
}

// params is everything that would change the numbers.
type params struct {
	Target       string            `json:"target"` // gateway | mock
	URL          string            `json:"url"`
	Model        string            `json:"model"`
	Mode         string            `json:"mode"` // open | closed
	Rate         float64           `json:"rate_rps,omitempty"`
	Workers      int               `json:"workers,omitempty"`
	Stream       bool              `json:"stream"`
	MaxTokens    int               `json:"max_tokens"`
	PromptChars  int               `json:"prompt_chars"`
	Keys         int               `json:"keys"`
	Warmup       string            `json:"warmup"`
	Duration     string            `json:"duration"`
	Repetitions  int               `json:"repetitions"`
	Workload     string            `json:"workload"`
	MockDefaults map[string]string `json:"mock_defaults,omitempty"`
	MaxInflight  int               `json:"max_inflight,omitempty"`
}

// runReport is one repetition.
type runReport struct {
	Index        int            `json:"index"`
	MeasureStart time.Time      `json:"measure_start"`
	MeasureEnd   time.Time      `json:"measure_end"`
	Requests     int            `json:"requests"`
	Errors       int            `json:"errors"`
	Overflow     int            `json:"inflight_overflow"`
	Throughput   float64        `json:"throughput_rps"`
	Statuses     map[string]int `json:"statuses"`
	CacheResults map[string]int `json:"cache_results,omitempty"`
	Providers    map[string]int `json:"providers,omitempty"`
	AttemptCount map[string]int `json:"attempts,omitempty"`
	ErrorSample  []string       `json:"error_sample,omitempty"`
	HitRate      float64        `json:"cache_hit_rate,omitempty"`
	ExpectedHit  float64        `json:"cache_hit_rate_expected,omitempty"`
	Latency      Summary        `json:"latency"`
	TTFT         *Summary       `json:"ttft,omitempty"`
	InterChunk   *Summary       `json:"inter_chunk,omitempty"`
	TTLB         *Summary       `json:"ttlb,omitempty"`
	Lag          Summary        `json:"scheduling_lag"`
	// Valid is false when this repetition's own numbers cannot be trusted
	// (the generator fell behind, or requests were never sent). Invalid
	// repetitions are excluded from the medians and listed in the report,
	// rather than silently averaged in with the good ones.
	Valid   bool     `json:"valid"`
	Invalid []string `json:"invalid_reasons,omitempty"`
}

// internalSummary is the gateway's own view, merged in by `loadgen analyze`
// from the bench log lines. It is the paired per-request overhead, which a
// difference of two percentiles measured on different requests is not.
type internalSummary struct {
	Source     string  `json:"source"`
	Requests   int     `json:"requests"`
	Overhead   Summary `json:"overhead"`
	Upstream   Summary `json:"upstream"`
	Total      Summary `json:"total"`
	UsageWrite Summary `json:"usage_write"`
	// Backoff is time deliberately spent asleep between retry attempts. It
	// is excluded from Overhead: the gateway chose to wait.
	Backoff Summary `json:"backoff"`
	// Embed is the semantic tier's embedding call, counted as upstream time.
	Embed *Summary `json:"embed,omitempty"`
	TTFT  *Summary `json:"ttft,omitempty"`
}

// env is the machine the numbers came from. A benchmark without this is an
// anecdote.
type env struct {
	GitSHA    string `json:"git_sha"`
	GitDirty  bool   `json:"git_dirty"`
	GoVersion string `json:"go_version"`
	OS        string `json:"os"`
	Arch      string `json:"arch"`
	Kernel    string `json:"kernel"`
	CPUModel  string `json:"cpu_model"`
	// CPUs is the machine's logical CPU count. runtime.NumCPU would report
	// the generator's own affinity, which is deliberately a subset.
	CPUs       int `json:"cpus"`
	GOMAXPROCS int `json:"gomaxprocs"`
	// LoadgenCPUs is the generator's own affinity, so a reader can see the
	// generator and the gateway were not sharing cores.
	LoadgenCPUs string `json:"loadgen_cpus"`
	Governor    string `json:"cpu_governor"`
}

func captureEnv() env {
	e := env{
		GoVersion:   runtime.Version(),
		OS:          runtime.GOOS,
		Arch:        runtime.GOARCH,
		CPUs:        machineCPUs(),
		GOMAXPROCS:  runtime.GOMAXPROCS(0),
		Kernel:      firstLine(readFile("/proc/sys/kernel/osrelease")),
		CPUModel:    cpuModel(),
		LoadgenCPUs: procField("Cpus_allowed_list"),
		Governor:    firstLine(readFile("/sys/devices/system/cpu/cpu0/cpufreq/scaling_governor")),
	}
	if out, err := exec.Command("git", "rev-parse", "HEAD").Output(); err == nil {
		e.GitSHA = strings.TrimSpace(string(out))
	}
	if out, err := exec.Command("git", "status", "--porcelain").Output(); err == nil {
		e.GitDirty = strings.TrimSpace(string(out)) != ""
	}
	return e
}

func itoa(n int) string     { return strconv.Itoa(n) }
func itoa64(n int64) string { return strconv.FormatInt(n, 10) }

func readFile(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return string(b)
}

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	return strings.TrimSpace(s)
}

// machineCPUs counts the CPUs the kernel knows about, not the ones this
// process is allowed to run on.
func machineCPUs() int {
	n := 0
	for line := range strings.SplitSeq(readFile("/proc/cpuinfo"), "\n") {
		if strings.HasPrefix(line, "processor") {
			n++
		}
	}
	if n == 0 {
		return runtime.NumCPU()
	}
	return n
}

func cpuModel() string {
	for line := range strings.SplitSeq(readFile("/proc/cpuinfo"), "\n") {
		if name, val, ok := strings.Cut(line, ":"); ok && strings.TrimSpace(name) == "model name" {
			return strings.TrimSpace(val)
		}
	}
	return ""
}

func procField(field string) string {
	for line := range strings.SplitSeq(readFile("/proc/self/status"), "\n") {
		if name, val, ok := strings.Cut(line, ":"); ok && strings.TrimSpace(name) == field {
			return strings.TrimSpace(val)
		}
	}
	return ""
}

// summarizeRun turns raw samples into the reported run, and decides whether
// the run is usable.
func summarizeRun(idx int, raw runResult, w workload, wantStream bool, maxLagUS int64) (runReport, []string) {
	r := runReport{
		Index: idx, MeasureStart: raw.measureStart, MeasureEnd: raw.measureEnd,
		Overflow: raw.overflow,
		Statuses: map[string]int{}, CacheResults: map[string]int{}, Providers: map[string]int{}, AttemptCount: map[string]int{},
	}
	var lat, ttft, ttlb, gaps, lag Dist
	hits := 0
	for _, s := range raw.samples {
		r.Requests++
		lag = append(lag, s.lag)
		r.Statuses[itoa(s.status)]++
		if s.cache != "" {
			r.CacheResults[s.cache]++
			if s.cache == "exact-hit" || s.cache == "semantic-hit" {
				hits++
			}
		}
		if s.provider != "" {
			r.Providers[s.provider]++
		}
		if s.attempts != "" {
			r.AttemptCount[s.attempts]++
		}
		if s.err != nil {
			r.Errors++
			if len(r.ErrorSample) < 5 {
				r.ErrorSample = append(r.ErrorSample, s.err.Error())
			}
			continue
		}
		lat = append(lat, s.latency)
		if wantStream {
			ttft = append(ttft, s.ttft)
			ttlb = append(ttlb, s.ttlb)
			gaps = append(gaps, s.gaps...)
		}
	}
	r.Latency, r.Lag = lat.Summarize(), lag.Summarize()
	if wantStream {
		t, l, g := ttft.Summarize(), ttlb.Summarize(), gaps.Summarize()
		r.TTFT, r.TTLB, r.InterChunk = &t, &l, &g
	}
	if d := raw.measureEnd.Sub(raw.measureStart).Seconds(); d > 0 {
		r.Throughput = float64(r.Requests-r.Errors) / d
	}
	if r.Requests > 0 && w != nil {
		r.HitRate = float64(hits) / float64(r.Requests)
		r.ExpectedHit = w.expectedHitRate()
	}

	var bad []string
	// The generator must not be the bottleneck. If it could not keep to the
	// schedule, the latencies it measured include its own delay and the run
	// says nothing about the gateway.
	if r.Lag.P99US > maxLagUS {
		bad = append(bad, "scheduling lag p99 "+itoa64(r.Lag.P99US)+"us exceeds "+itoa64(maxLagUS)+"us: the generator fell behind")
	}
	if raw.overflow > 0 {
		bad = append(bad, itoa(raw.overflow)+" requests were never sent (in-flight cap reached)")
	}
	if r.Requests == 0 {
		bad = append(bad, "no samples in the measurement window")
	}
	r.Valid, r.Invalid = len(bad) == 0, bad
	return r, bad
}

// aggregate reduces the repetitions to medians and spreads, over the
// repetitions that are usable. A run where the generator fell behind
// measured the generator, not the gateway, so folding it into the median
// would quietly corrupt every figure; it stays in Runs and in the report.
func (res *result) aggregate(runs []runReport, wantStream bool) {
	res.Runs = runs
	usable := make([]runReport, 0, len(runs))
	for _, r := range runs {
		if r.Valid {
			usable = append(usable, r)
		}
	}
	if len(usable) == 0 {
		// Nothing usable: report what there is rather than an empty table,
		// with the result already marked invalid.
		usable = runs
	}
	pick := func(get func(runReport) *Summary) []Summary {
		var out []Summary
		for _, r := range usable {
			if s := get(r); s != nil {
				out = append(out, *s)
			}
		}
		return out
	}
	res.Latency = medianSummary(pick(func(r runReport) *Summary { return &r.Latency }))
	res.Lag = medianSummary(pick(func(r runReport) *Summary { return &r.Lag }))
	if wantStream {
		t := medianSummary(pick(func(r runReport) *Summary { return r.TTFT }))
		l := medianSummary(pick(func(r runReport) *Summary { return r.TTLB }))
		g := medianSummary(pick(func(r runReport) *Summary { return r.InterChunk }))
		res.TTFT, res.TTLB, res.InterChunk = &t, &l, &g
	}
	res.Valid = len(res.Invalid) == 0
	slices.Sort(res.Invalid)
	res.Invalid = slices.Compact(res.Invalid)
}

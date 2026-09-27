package main

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// scenario is one measurement. The registry below is the whole experiment
// plan; scripts/bench.sh just runs each name in turn.
//
// Mock behaviour is per model and persistent (POST /mock/defaults), because
// the gateway never forwards a client's headers upstream: a load generator
// cannot ask the mock for 25ms of latency on the request itself.
type scenario struct {
	Name string
	Desc string
	// Target is where the load goes: "gateway" or "mock". The mock arms are
	// the baseline the gateway's numbers are subtracted from.
	Target string
	// Model is the name in the request body: a gateway model name, or the
	// upstream model name when talking to the mock directly.
	Model     string
	Stream    bool
	Mode      string // "open" (default) or "closed" (throughput sweep only)
	Rate      float64
	Workers   int
	MaxTokens int
	// Keys is how many distinct API keys to rotate over: 1 puts every
	// request on one rate-limit bucket, many spreads them across buckets.
	Keys int
	// MockDefaults are installed before the run, keyed by upstream model.
	MockDefaults map[string]map[string]string
	// Workload decides which prompts repeat, which is what decides the
	// cache hit rate. It takes the repetition number so that a scenario
	// whose point is "nothing repeats" can start each repetition with
	// prompts the cache has never seen; otherwise repetition 2 replays
	// repetition 1's prompts and measures the hit path instead.
	Workload func(run int) workload
	// Prime, when set, is the tier a priming request must reach before the
	// run starts ("exact-hit" or "semantic-hit"): cache writes are async,
	// so a hit scenario that started immediately would measure misses.
	Prime string
}

// benchPrompt is the padded prompt length in characters, kept the same in
// every scenario so the limiter reserves the same number of tokens.
const benchPrompt = 512

// upstreamModel is the model name the mock sees. Both bench models route to
// it, so one set of mock defaults covers the gateway and the direct arm.
const (
	upstreamModel = "bench-model"
	downModel     = "bench-down"
	embedModel    = "text-embedding-3-small"
)

// chatLatency is the mock's fixed, zero-jitter response time. It is
// deliberately far faster than a real LLM: the point is to make the
// gateway's own overhead a measurable fraction. The README has to state
// this, and restate the overhead against realistic provider latency.
var chatDefaults = map[string]string{
	"X-Mock-Latency":       "25ms",
	"X-Mock-Output-Tokens": "64",
}

var streamDefaults = map[string]string{
	"X-Mock-TTFT":          "25ms",
	"X-Mock-Chunk-Delay":   "5ms",
	"X-Mock-Output-Tokens": "64",
}

// embedDefaults gives the embedding endpoint a stated, realistic latency;
// the semantic tier pays it on every exact miss.
var embedDefaults = map[string]string{"X-Mock-Latency": "20ms"}

func scenarios() map[string]scenario {
	list := []scenario{
		{
			Name: "direct-json", Desc: "Baseline: generator straight to the mock, non-streaming",
			Target: "mock", Model: upstreamModel, Rate: 200, MaxTokens: 64, Keys: 1,
			MockDefaults: map[string]map[string]string{upstreamModel: chatDefaults},
			Workload:     func(run int) workload { return uniqueWorkload{prefix: fmt.Sprintf("direct-r%d", run)} },
		},
		{
			Name: "gw-json", Desc: "Gateway, non-streaming, cache off: the added-latency headline",
			Target: "gateway", Model: "bench-nocache", Rate: 200, MaxTokens: 64, Keys: 1,
			MockDefaults: map[string]map[string]string{upstreamModel: chatDefaults},
			Workload:     func(run int) workload { return uniqueWorkload{prefix: fmt.Sprintf("gw-r%d", run)} },
		},
		{
			Name: "direct-stream", Desc: "Baseline: generator straight to the mock, streaming",
			Target: "mock", Model: upstreamModel, Stream: true, Rate: 100, MaxTokens: 64, Keys: 1,
			MockDefaults: map[string]map[string]string{upstreamModel: streamDefaults},
			Workload:     func(run int) workload { return uniqueWorkload{prefix: fmt.Sprintf("direct-s-r%d", run)} },
		},
		{
			Name: "gw-stream", Desc: "Gateway, streaming: added TTFT, inter-chunk delay and TTLB",
			Target: "gateway", Model: "bench-nocache", Stream: true, Rate: 100, MaxTokens: 64, Keys: 1,
			MockDefaults: map[string]map[string]string{upstreamModel: streamDefaults},
			Workload:     func(run int) workload { return uniqueWorkload{prefix: fmt.Sprintf("gw-s-r%d", run)} },
		},
		{
			Name: "limiter-1key", Desc: "All load on one rate-limit bucket: the limiter's contention cost",
			Target: "gateway", Model: "bench-nocache", Rate: 400, MaxTokens: 64, Keys: 1,
			MockDefaults: map[string]map[string]string{upstreamModel: chatDefaults},
			Workload:     func(run int) workload { return uniqueWorkload{prefix: fmt.Sprintf("lim1-r%d", run)} },
		},
		{
			Name: "limiter-manykeys", Desc: "Same rate spread over many keys: the bucket index's cost",
			Target: "gateway", Model: "bench-nocache", Rate: 400, MaxTokens: 64, Keys: 0, // 0 = all supplied keys
			MockDefaults: map[string]map[string]string{upstreamModel: chatDefaults},
			Workload:     func(run int) workload { return uniqueWorkload{prefix: fmt.Sprintf("limN-r%d", run)} },
		},
		{
			Name: "cache-miss", Desc: "Cache on, no prompt ever repeats: miss path including the embedding call",
			Target: "gateway", Model: "bench-cache", Rate: 100, MaxTokens: 64, Keys: 1,
			MockDefaults: map[string]map[string]string{upstreamModel: chatDefaults, embedModel: embedDefaults},
			Workload:     func(run int) workload { return uniqueWorkload{prefix: fmt.Sprintf("miss-r%d", run)} },
		},
		{
			Name: "cache-exact-hit", Desc: "Every request repeats one prompt: exact tier, no upstream, no embedding",
			Target: "gateway", Model: "bench-cache", Rate: 400, MaxTokens: 64, Keys: 1, Prime: "exact-hit",
			MockDefaults: map[string]map[string]string{upstreamModel: chatDefaults, embedModel: embedDefaults},
			Workload:     func(int) workload { return fixedWorkload{text: "the one cached question"} },
		},
		{
			Name: "cache-semantic-hit", Desc: "Every request is a paraphrase: embedding call plus an HNSW lookup",
			Target: "gateway", Model: "bench-cache", Rate: 200, MaxTokens: 64, Keys: 1, Prime: "semantic-hit",
			MockDefaults: map[string]map[string]string{upstreamModel: chatDefaults, embedModel: embedDefaults},
			Workload:     func(int) workload { return nearDupWorkload{group: "sem", dist: 0.03} },
		},
		{
			Name: "failover-503", Desc: "Primary always 503: retry, then failover to the second target",
			Target: "gateway", Model: "bench-failover", Rate: 100, MaxTokens: 64, Keys: 1,
			MockDefaults: map[string]map[string]string{
				upstreamModel: chatDefaults,
				downModel:     {"X-Mock-Status": "503"},
			},
			Workload: func(run int) workload { return uniqueWorkload{prefix: fmt.Sprintf("fo-r%d", run)} },
		},
		{
			Name: "sweep-gw", Desc: "Closed-loop sweep against the gateway: where p99 breaks",
			Target: "gateway", Model: "bench-nocache", Mode: "closed", Workers: 16, MaxTokens: 64, Keys: 0,
			MockDefaults: map[string]map[string]string{upstreamModel: chatDefaults},
			Workload:     func(run int) workload { return uniqueWorkload{prefix: fmt.Sprintf("sweep-r%d", run)} },
		},
		{
			Name: "sweep-direct", Desc: "The same sweep against the mock: proves the mock is not the ceiling",
			Target: "mock", Model: upstreamModel, Mode: "closed", Workers: 16, MaxTokens: 64, Keys: 1,
			MockDefaults: map[string]map[string]string{upstreamModel: chatDefaults},
			Workload:     func(run int) workload { return uniqueWorkload{prefix: fmt.Sprintf("sweep-d-r%d", run)} },
		},
		{
			Name: "hitrate-zipf", Desc: "Zipf mix of repeats, paraphrases and one-offs: measured vs expected hit rate",
			Target: "gateway", Model: "bench-cache", Rate: 200, MaxTokens: 64, Keys: 1,
			MockDefaults: map[string]map[string]string{upstreamModel: chatDefaults, embedModel: embedDefaults},
			Workload: func(run int) workload {
				return newZipfWorkload(fmt.Sprintf("r%d", run), 1000, 1.1, 0.2, 0.2, stableSeed("hitrate-zipf"))
			},
		},
	}
	m := make(map[string]scenario, len(list))
	for _, s := range list {
		m[s.Name] = s
	}
	return m
}

// installDefaults sets the mock's per-model behaviour for a scenario.
func installDefaults(ctx context.Context, adminURL string, defs map[string]map[string]string) error {
	for model, hdrs := range defs {
		body := `{"model":` + strconv.Quote(model) + `,"headers":{`
		var parts []string
		for k, v := range hdrs {
			parts = append(parts, strconv.Quote(k)+":"+strconv.Quote(v))
		}
		body += strings.Join(parts, ",") + "}}"
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, adminURL+"/mock/defaults", strings.NewReader(body))
		if err != nil {
			return err
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return fmt.Errorf("set mock defaults for %s: %w", model, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusNoContent {
			return fmt.Errorf("set mock defaults for %s: status %d", model, resp.StatusCode)
		}
	}
	return nil
}

// primeCache sends the scenario's prompt until the gateway reports the tier
// the scenario is about. Cache writes are queued to one worker, so the entry
// is not readable the instant the first response is: a hit scenario that
// skipped this would measure the miss path for its first seconds.
func primeCache(ctx context.Context, c *client, key string, req chatRequest, wantTier string, w workload) error {
	// A workload whose requests are paraphrases has to name the entry they
	// paraphrase; otherwise the priming request is itself a paraphrase and
	// nothing the run sends will be close enough to it.
	type primer interface{ primePrompt() string }
	deadline := time.Now().Add(15 * time.Second)
	for attempt := 0; time.Now().Before(deadline); attempt++ {
		text := w.prompt(attempt)
		if p, ok := w.(primer); ok && attempt%2 == 0 {
			text = p.primePrompt()
		}
		r := req
		r.Messages = []chatMessage{{Role: "user", Content: padTo(text, benchPrompt)}}
		s := c.do(ctx, time.Now(), key, r)
		if s.err != nil {
			return fmt.Errorf("priming request: %w", s.err)
		}
		if s.cache == wantTier {
			return nil
		}
		time.Sleep(200 * time.Millisecond)
	}
	return fmt.Errorf("cache never reported %q while priming", wantTier)
}

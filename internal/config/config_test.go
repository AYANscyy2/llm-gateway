package config

import (
	"strings"
	"testing"
	"time"
)

const validYAML = `
defaults:
  max_tokens: 512
  rpm: 30
providers:
  - name: mock
    type: anthropic
    base_url: http://localhost:9090
    api_key_env: MOCK_KEY
    request_timeout: 5s
  - name: oai
    type: openai
    base_url: http://localhost:9090
    api_key_env: MOCK_KEY
models:
  - name: gpt-4o-mini
    targets:
      - provider: oai
        upstream_model: gpt-4o-mini
      - provider: mock
        upstream_model: claude-mock
        cross_model: true
  - name: big
    targets:
      - provider: mock
        upstream_model: claude-big
      - provider: oai
        upstream_model: claude-big
    default_max_tokens: 4096
`

func env(m map[string]string) func(string) (string, bool) {
	return func(k string) (string, bool) { v, ok := m[k]; return v, ok }
}

func TestParseValid(t *testing.T) {
	cfg, err := Parse([]byte(validYAML), env(map[string]string{
		"MOCK_KEY":            "secret",
		"LLMGW_ADDR":          ":9999",
		"LLMGW_DRAIN_TIMEOUT": "3s",
		"LLMGW_DATABASE_URL":  "postgres://x",
	}))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got := cfg.Providers["mock"].APIKey; got != "secret" {
		t.Errorf("APIKey = %q, want secret", got)
	}
	if got := cfg.Providers["mock"].RequestTimeout; got != 5*time.Second {
		t.Errorf("RequestTimeout = %v, want 5s", got)
	}
	if got := cfg.Models["gpt-4o-mini"].DefaultMaxTokens; got != 512 {
		t.Errorf("DefaultMaxTokens fallback = %d, want 512", got)
	}
	if got := cfg.Models["big"].DefaultMaxTokens; got != 4096 {
		t.Errorf("DefaultMaxTokens explicit = %d, want 4096", got)
	}
	if got := cfg.Providers["oai"].Type; got != ProviderOpenAI {
		t.Errorf("oai type = %q, want openai", got)
	}
	want := []Target{{Provider: "oai", UpstreamModel: "gpt-4o-mini"}, {Provider: "mock", UpstreamModel: "claude-mock", CrossModel: true}}
	if got := cfg.Models["gpt-4o-mini"].Targets; len(got) != 2 || got[0] != want[0] || got[1] != want[1] {
		t.Errorf("targets = %+v, want %+v", got, want)
	}
	if cfg.Retry != (Retry{MaxAttempts: 2, BaseDelay: 200 * time.Millisecond, MaxDelay: 2 * time.Second, RetryAfterCap: 5 * time.Second}) {
		t.Errorf("retry defaults = %+v", cfg.Retry)
	}
	if cfg.Breaker != (Breaker{FailureThreshold: 5, Cooldown: 30 * time.Second}) {
		t.Errorf("breaker defaults = %+v", cfg.Breaker)
	}
	if cfg.Defaults.RPM != 30 || cfg.Defaults.TPM != 100_000 {
		t.Errorf("rate limit defaults = rpm %d tpm %d, want 30/100000", cfg.Defaults.RPM, cfg.Defaults.TPM)
	}
	if cfg.Server.Addr != ":9999" || cfg.Server.DrainTimeout != 3*time.Second || cfg.Server.DatabaseURL != "postgres://x" {
		t.Errorf("Server = %+v", cfg.Server)
	}
}

func TestParseErrors(t *testing.T) {
	cases := []struct {
		name string
		yaml string
		env  map[string]string
		want string // substring of the error
	}{
		{
			name: "duplicate provider",
			yaml: strings.Replace(validYAML, "providers:\n", "providers:\n  - name: mock\n    type: anthropic\n    base_url: http://x\n    api_key_env: MOCK_KEY\n", 1),
			env:  map[string]string{"MOCK_KEY": "k", "LLMGW_DATABASE_URL": "postgres://x"},
			want: `provider "mock": duplicate name`,
		},
		{
			name: "model references missing provider",
			yaml: strings.Replace(validYAML, "provider: mock\n        upstream_model: claude-big", "provider: nope\n        upstream_model: claude-big", 1),
			env:  map[string]string{"MOCK_KEY": "k", "LLMGW_DATABASE_URL": "postgres://x"},
			want: `model "big": targets[0]: provider "nope" is not defined`,
		},
		{
			name: "model without targets",
			yaml: strings.Replace(validYAML, "  - name: big\n    targets:\n      - provider: mock\n        upstream_model: claude-big\n      - provider: oai\n        upstream_model: claude-big\n", "  - name: big\n", 1),
			env:  map[string]string{"MOCK_KEY": "k", "LLMGW_DATABASE_URL": "postgres://x"},
			want: `model "big": at least one target is required`,
		},
		{
			name: "legacy flat model shape is rejected",
			yaml: strings.Replace(validYAML, "  - name: big\n    targets:\n      - provider: mock\n        upstream_model: claude-big\n      - provider: oai\n        upstream_model: claude-big\n", "  - name: big\n    provider: mock\n    upstream_model: claude-big\n", 1),
			env:  map[string]string{"MOCK_KEY": "k", "LLMGW_DATABASE_URL": "postgres://x"},
			want: "field provider not found",
		},
		{
			name: "target missing upstream_model",
			yaml: strings.Replace(validYAML, "      - provider: oai\n        upstream_model: claude-big\n", "      - provider: oai\n", 1),
			env:  map[string]string{"MOCK_KEY": "k", "LLMGW_DATABASE_URL": "postgres://x"},
			want: `model "big": targets[1]: upstream_model is required`,
		},
		{
			name: "duplicate target",
			yaml: strings.Replace(validYAML, "      - provider: oai\n        upstream_model: claude-big\n", "      - provider: mock\n        upstream_model: claude-big\n", 1),
			env:  map[string]string{"MOCK_KEY": "k", "LLMGW_DATABASE_URL": "postgres://x"},
			want: `model "big": targets[1]: duplicate target mock/claude-big`,
		},
		{
			name: "different upstream_model without cross_model",
			yaml: strings.Replace(validYAML, "        upstream_model: claude-mock\n        cross_model: true\n", "        upstream_model: claude-mock\n", 1),
			env:  map[string]string{"MOCK_KEY": "k", "LLMGW_DATABASE_URL": "postgres://x"},
			want: `model "gpt-4o-mini": targets[1]: upstream_model "claude-mock" differs from the primary "gpt-4o-mini"; set cross_model: true`,
		},
		{
			name: "cross_model on the primary",
			yaml: strings.Replace(validYAML, "      - provider: oai\n        upstream_model: gpt-4o-mini\n", "      - provider: oai\n        upstream_model: gpt-4o-mini\n        cross_model: true\n", 1),
			env:  map[string]string{"MOCK_KEY": "k", "LLMGW_DATABASE_URL": "postgres://x"},
			want: `model "gpt-4o-mini": targets[0]: cross_model is not allowed on the primary target`,
		},
		{
			name: "bad base_url",
			yaml: strings.Replace(validYAML, "http://localhost:9090", "localhost:9090", 1),
			env:  map[string]string{"MOCK_KEY": "k", "LLMGW_DATABASE_URL": "postgres://x"},
			want: "base_url",
		},
		{
			name: "missing api key env",
			yaml: validYAML,
			env:  map[string]string{"LLMGW_DATABASE_URL": "postgres://x"},
			want: "environment variable MOCK_KEY is not set",
		},
		{
			name: "unknown provider type",
			yaml: strings.Replace(validYAML, "type: openai", "type: cohere", 1),
			env:  map[string]string{"MOCK_KEY": "k", "LLMGW_DATABASE_URL": "postgres://x"},
			want: `unknown type "cohere"`,
		},
		{
			name: "no models",
			yaml: validYAML[:strings.Index(validYAML, "models:")],
			env:  map[string]string{"MOCK_KEY": "k", "LLMGW_DATABASE_URL": "postgres://x"},
			want: "at least one model is required",
		},
		{
			name: "unknown yaml field",
			yaml: strings.Replace(validYAML, "request_timeout: 5s", "timeout: 5s", 1),
			env:  map[string]string{"MOCK_KEY": "k", "LLMGW_DATABASE_URL": "postgres://x"},
			want: "field timeout not found",
		},
		{
			name: "bad drain timeout",
			yaml: validYAML,
			env:  map[string]string{"MOCK_KEY": "k", "LLMGW_DRAIN_TIMEOUT": "soon", "LLMGW_DATABASE_URL": "postgres://x"},
			want: "LLMGW_DRAIN_TIMEOUT",
		},
		{
			name: "negative rpm",
			yaml: strings.Replace(validYAML, "rpm: 30", "rpm: -1", 1),
			env:  map[string]string{"MOCK_KEY": "k", "LLMGW_DATABASE_URL": "postgres://x"},
			want: "defaults.rpm must be between 1 and 50000000",
		},
		{
			name: "tpm too large",
			yaml: strings.Replace(validYAML, "rpm: 30", "tpm: 50000001", 1),
			env:  map[string]string{"MOCK_KEY": "k", "LLMGW_DATABASE_URL": "postgres://x"},
			want: "defaults.tpm must be between 1 and 50000000",
		},
		{
			name: "retry max_attempts too large",
			yaml: "retry:\n  max_attempts: 11\n" + validYAML,
			env:  map[string]string{"MOCK_KEY": "k", "LLMGW_DATABASE_URL": "postgres://x"},
			want: "retry.max_attempts must be between 1 and 10",
		},
		{
			name: "retry negative delay",
			yaml: "retry:\n  base_delay: -1s\n" + validYAML,
			env:  map[string]string{"MOCK_KEY": "k", "LLMGW_DATABASE_URL": "postgres://x"},
			want: "retry.base_delay must be positive",
		},
		{
			name: "retry max_delay below base_delay",
			yaml: "retry:\n  base_delay: 3s\n  max_delay: 1s\n" + validYAML,
			env:  map[string]string{"MOCK_KEY": "k", "LLMGW_DATABASE_URL": "postgres://x"},
			want: "retry.max_delay (1s) must be at least retry.base_delay (3s)",
		},
		{
			name: "breaker negative threshold",
			yaml: "breaker:\n  failure_threshold: -1\n" + validYAML,
			env:  map[string]string{"MOCK_KEY": "k", "LLMGW_DATABASE_URL": "postgres://x"},
			want: "breaker.failure_threshold must be positive",
		},
		{
			name: "breaker negative cooldown",
			yaml: "breaker:\n  cooldown: -5s\n" + validYAML,
			env:  map[string]string{"MOCK_KEY": "k", "LLMGW_DATABASE_URL": "postgres://x"},
			want: "breaker.cooldown must be positive",
		},
		{
			name: "missing database url",
			yaml: validYAML,
			env:  map[string]string{"MOCK_KEY": "k"},
			want: "LLMGW_DATABASE_URL is required",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Parse([]byte(tc.yaml), env(tc.env))
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.want)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error %q does not contain %q", err, tc.want)
			}
		})
	}
}

func TestParseRetryExplicit(t *testing.T) {
	cfg, err := Parse([]byte("retry:\n  max_attempts: 3\n  base_delay: 100ms\n  max_delay: 1s\n  retry_after_cap: 2s\n"+validYAML),
		env(map[string]string{"MOCK_KEY": "k", "LLMGW_DATABASE_URL": "postgres://x"}))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Retry != (Retry{MaxAttempts: 3, BaseDelay: 100 * time.Millisecond, MaxDelay: time.Second, RetryAfterCap: 2 * time.Second}) {
		t.Errorf("retry = %+v", cfg.Retry)
	}
	cfg, err = Parse([]byte("breaker:\n  failure_threshold: 2\n  cooldown: 10s\n"+validYAML),
		env(map[string]string{"MOCK_KEY": "k", "LLMGW_DATABASE_URL": "postgres://x"}))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Breaker != (Breaker{FailureThreshold: 2, Cooldown: 10 * time.Second}) {
		t.Errorf("breaker = %+v", cfg.Breaker)
	}
}

func TestParseReportsAllErrors(t *testing.T) {
	_, err := Parse([]byte("providers: []\nmodels: []\n"), env(nil))
	if err == nil {
		t.Fatal("expected error")
	}
	for _, want := range []string{"at least one provider", "at least one model"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q missing %q", err, want)
		}
	}
}

const cachedYAML = `
cache:
  embedding:
    provider: oai
    model: text-embedding-3-small
    dims: 1536
    pricing: {input_per_million_usd: 0.02}
providers:
  - name: oai
    type: openai
    base_url: http://localhost:9090
    api_key_env: MOCK_KEY
  - name: mock
    type: anthropic
    base_url: http://localhost:9090
    api_key_env: MOCK_KEY
models:
  - name: gpt-4o-mini
    cache:
      enabled: true
    targets:
      - provider: oai
        upstream_model: gpt-4o-mini
        pricing: {input_per_million_usd: 0.15, output_per_million_usd: 0.60}
`

func TestParseCache(t *testing.T) {
	e := env(map[string]string{"MOCK_KEY": "k", "LLMGW_DATABASE_URL": "postgres://x"})
	cfg, err := Parse([]byte(cachedYAML), e)
	if err != nil {
		t.Fatal(err)
	}
	want := Cache{
		LookupTimeout: 200 * time.Millisecond, WriteQueue: 1024, JanitorInterval: time.Minute,
		Embedding: Embedding{Provider: "oai", Model: "text-embedding-3-small", Dims: 1536, Timeout: 2 * time.Second, MaxInputChars: 32_000, Pricing: Pricing{InputPerMillionUSD: 0.02}},
		ANN:       ANN{EFSearch: 40, MaxScanTuples: 20_000},
	}
	if cfg.Cache != want {
		t.Errorf("cache defaults:\n got %+v\nwant %+v", cfg.Cache, want)
	}
	m := cfg.Models["gpt-4o-mini"]
	if m.Cache != (ModelCache{Enabled: true, Threshold: 0.95, TTL: time.Hour}) {
		t.Errorf("model cache defaults: %+v", m.Cache)
	}
	if p := m.Targets[0].Pricing.Price(); p.InputNanoUSD != 150 || p.OutputNanoUSD != 600 || p.Cost(1000, 10) != 150_000+6_000 {
		t.Errorf("price: %+v", p)
	}
	if p := cfg.Cache.Embedding.Pricing.Price(); p.InputNanoUSD != 20 || p.OutputNanoUSD != 0 {
		t.Errorf("embedding price: %+v", p)
	}

	// Without any cached model the embedding block is optional.
	if _, err := Parse([]byte(validYAML), e); err != nil {
		t.Errorf("no cache, no embedding block: %v", err)
	}

	cases := []struct {
		name string
		yaml string
		want string
	}{
		{"embedding block required", strings.Replace(cachedYAML, "    provider: oai\n    model: text-embedding-3-small\n    dims: 1536\n", "", 1), "cache.embedding.provider is required"},
		{"embedding provider unknown", strings.Replace(cachedYAML, "provider: oai\n    model:", "provider: nope\n    model:", 1), `cache.embedding.provider "nope" is not defined`},
		{"embedding provider must be openai type", strings.Replace(cachedYAML, "provider: oai\n    model:", "provider: mock\n    model:", 1), `must be type openai`},
		{"dims", strings.Replace(cachedYAML, "dims: 1536", "dims: 0", 1), "cache.embedding.dims must be positive"},
		{"negative pricing", strings.Replace(cachedYAML, "input_per_million_usd: 0.15", "input_per_million_usd: -1", 1), "targets[0]: pricing: prices must not be negative"},
		{"threshold range", strings.Replace(cachedYAML, "enabled: true", "enabled: true\n      threshold: 1.5", 1), "cache.threshold must be in (0, 1]"},
		{"ttl", strings.Replace(cachedYAML, "enabled: true", "enabled: true\n      ttl: -1s", 1), "cache.ttl must be positive"},
		{"lookup timeout", strings.Replace(cachedYAML, "cache:\n", "cache:\n  lookup_timeout: -1ms\n", 1), "cache.lookup_timeout must be positive"},
		{"ann", strings.Replace(cachedYAML, "cache:\n", "cache:\n  ann: {ef_search: -1}\n", 1), "cache.ann.ef_search must be positive"},
		{"unknown cache field", strings.Replace(cachedYAML, "cache:\n", "cache:\n  ttl: 1h\n", 1), "field ttl not found"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Parse([]byte(tc.yaml), e)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("want error containing %q, got %v", tc.want, err)
			}
		})
	}
}

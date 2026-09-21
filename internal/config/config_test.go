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
models:
  - name: gpt-4o-mini
    provider: mock
    upstream_model: claude-mock
  - name: big
    provider: mock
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
			yaml: strings.Replace(validYAML, "provider: mock\n    upstream_model: claude-big", "provider: nope\n    upstream_model: claude-big", 1),
			env:  map[string]string{"MOCK_KEY": "k", "LLMGW_DATABASE_URL": "postgres://x"},
			want: `model "big": provider "nope" is not defined`,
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
			yaml: strings.Replace(validYAML, "type: anthropic", "type: cohere", 1),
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

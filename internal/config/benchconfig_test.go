package config_test

import (
	"os"
	"testing"

	"llmgw/internal/config"
)

// TestBenchConfigParses keeps the committed benchmark topology honest: it is
// only loaded by scripts/bench.sh, so without this test a change to config
// validation would break the benchmarks silently, months later.
func TestBenchConfigParses(t *testing.T) {
	raw, err := os.ReadFile("../../config.bench.yaml")
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Parse(raw, func(k string) (string, bool) {
		switch k {
		case "OPENAI_API_KEY", "ANTHROPIC_API_KEY":
			return "mock-key", true
		case "LLMGW_DATABASE_URL":
			return "postgres://unused", true
		}
		return "", false
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"bench-nocache", "bench-cache", "bench-failover"} {
		if _, ok := cfg.Models[name]; !ok {
			t.Errorf("model %q is missing; a scenario names it", name)
		}
	}
	if cfg.Models["bench-nocache"].Cache.Enabled {
		t.Error("bench-nocache must have the cache off: it is the baseline")
	}
	if !cfg.Models["bench-cache"].Cache.Enabled {
		t.Error("bench-cache must have the cache on")
	}
	if n := len(cfg.Models["bench-failover"].Targets); n != 2 {
		t.Errorf("bench-failover has %d targets, want 2", n)
	}
	// The high threshold is the point of the bench config (see its comment):
	// with the shipped value the failover scenario would measure the
	// breaker's skip path instead.
	if cfg.Breaker.FailureThreshold < 1000 {
		t.Errorf("breaker.failure_threshold = %d; the failover scenario needs it effectively disabled", cfg.Breaker.FailureThreshold)
	}
}

package cache

import "expvar"

// Metrics are the cache counters. They live in an expvar.Map so a process
// can expose them at /debug/vars with no dependency; expvar.Map is
// internally synchronized, so counting from request goroutines needs no
// lock here. The map is not registered with the global expvar registry
// until Publish is called, which keeps tests free to build as many
// Metrics as they like (expvar.Publish panics on a duplicate name).
type Metrics struct {
	m      *expvar.Map
	bypass *expvar.Map
}

// Counter names.
const (
	MetricExactHits       = "exact_hits"
	MetricSemanticHits    = "semantic_hits"
	MetricMisses          = "misses"
	MetricBypass          = "bypass" // nested map keyed by reason
	MetricEmbeddingErrors = "embedding_errors"
	MetricWriteDrops      = "write_drops"
	MetricWriteErrors     = "write_errors"
)

// NewMetrics builds an unpublished counter set with every key present, so
// a scrape before the first request sees zeros rather than absent keys.
func NewMetrics() *Metrics {
	m := new(expvar.Map).Init()
	bypass := new(expvar.Map).Init()
	for _, k := range []string{MetricExactHits, MetricSemanticHits, MetricMisses, MetricEmbeddingErrors, MetricWriteDrops, MetricWriteErrors} {
		m.Add(k, 0)
	}
	for _, r := range []string{ReasonDisabled, ReasonInvalid, ReasonHeader, ReasonTemperature, ReasonOversized, ReasonStoreError, ReasonEmbeddingError} {
		bypass.Add(r, 0)
	}
	m.Set(MetricBypass, bypass)
	return &Metrics{m: m, bypass: bypass}
}

// Publish registers the counters under name in the process-wide expvar
// registry. Call it once, from main.
func (m *Metrics) Publish(name string) { expvar.Publish(name, m.m) }

// Var exposes the map for tests and any other in-process reader.
func (m *Metrics) Var() expvar.Var { return m.m }

// Get reads one top-level counter.
func (m *Metrics) Get(name string) int64 {
	if v, ok := m.m.Get(name).(*expvar.Int); ok {
		return v.Value()
	}
	return 0
}

// Bypasses reads the counter for one bypass reason.
func (m *Metrics) Bypasses(reason string) int64 {
	if v, ok := m.bypass.Get(reason).(*expvar.Int); ok {
		return v.Value()
	}
	return 0
}

func (m *Metrics) add(name string) { m.m.Add(name, 1) }

func (m *Metrics) addBypass(reason string) { m.bypass.Add(reason, 1) }

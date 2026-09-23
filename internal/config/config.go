// Package config loads and validates the gateway configuration.
//
// Provider/model topology comes from config.yaml; operational knobs (listen
// address, drain timeout) come from environment variables so the same file
// works across environments.
package config

import (
	"errors"
	"fmt"
	"math"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"llmgw/internal/usage"
)

// ProviderType identifies which wire protocol a provider speaks.
type ProviderType string

const (
	ProviderAnthropic ProviderType = "anthropic"
	// ProviderOpenAI is any endpoint speaking the OpenAI Chat Completions
	// wire format: OpenAI itself, vLLM, the mock.
	ProviderOpenAI ProviderType = "openai"
)

// Provider is one upstream endpoint.
type Provider struct {
	Name      string       `yaml:"name"`
	Type      ProviderType `yaml:"type"`
	BaseURL   string       `yaml:"base_url"`
	APIKeyEnv string       `yaml:"api_key_env"`
	// APIKey is resolved from APIKeyEnv at load time; never serialized.
	APIKey string `yaml:"-"`
	// RequestTimeout bounds a whole non-streaming upstream call.
	RequestTimeout time.Duration `yaml:"request_timeout"`
}

// Model maps a client-facing model name to an ordered chain of upstream
// targets. Targets[0] is the primary; the rest are tried in order when the
// gateway fails over.
type Model struct {
	Name    string   `yaml:"name"`
	Targets []Target `yaml:"targets"`
	// DefaultMaxTokens is used when the client omits max_tokens. Anthropic
	// requires it. Zero means "use Defaults.MaxTokens".
	DefaultMaxTokens int        `yaml:"default_max_tokens"`
	Cache            ModelCache `yaml:"cache"`
}

// Target is one (provider, upstream model) pair in a model's chain.
type Target struct {
	Provider      string `yaml:"provider"`
	UpstreamModel string `yaml:"upstream_model"`
	// CrossModel declares that this target serves a different model than the
	// primary. It is required whenever UpstreamModel differs from
	// Targets[0].UpstreamModel, and a response served by such a target
	// reports UpstreamModel in its model field instead of the requested name.
	CrossModel bool `yaml:"cross_model"`
	// Pricing is what this target charges; omitted means costs record as 0.
	Pricing Pricing `yaml:"pricing"`
}

// Pricing is a provider's list price in USD per million tokens. It is
// converted once, at load, to integer nano-USD per token (Price) so that
// every cost computed afterwards is an exact integer multiply.
type Pricing struct {
	InputPerMillionUSD  float64 `yaml:"input_per_million_usd"`
	OutputPerMillionUSD float64 `yaml:"output_per_million_usd"`
}

// Price converts to nano-USD per token. $1 per million tokens is 1000
// nano-USD per token, so prices quoted to three decimal places of a
// dollar-per-million (every real list price) convert without rounding.
func (p Pricing) Price() usage.Price {
	return usage.Price{
		InputNanoUSD:  int64(math.Round(p.InputPerMillionUSD * 1000)),
		OutputNanoUSD: int64(math.Round(p.OutputPerMillionUSD * 1000)),
	}
}

// ModelCache is a model's response-cache policy. Caching is off unless
// Enabled is set.
type ModelCache struct {
	Enabled bool `yaml:"enabled"`
	// Threshold is the minimum cosine similarity for a semantic hit.
	Threshold float64 `yaml:"threshold"`
	// TTL is how long an entry is served after it was written.
	TTL time.Duration `yaml:"ttl"`
	// AllowNonzeroTemperature caches requests with temperature > 0 too. Off
	// by default: a sampled answer is one of many, and a cache would pin it.
	AllowNonzeroTemperature bool `yaml:"allow_nonzero_temperature"`
}

// Cache holds the gateway-wide cache settings.
type Cache struct {
	// LookupTimeout bounds one cache lookup (exact tier query); past it the
	// request is served from upstream.
	LookupTimeout time.Duration `yaml:"lookup_timeout"`
	// WriteQueue is the capacity of the async write queue; a full queue
	// drops the write and counts it.
	WriteQueue int `yaml:"write_queue"`
	// JanitorInterval is how often expired entries are deleted.
	JanitorInterval time.Duration `yaml:"janitor_interval"`
	// Embedding configures the semantic tier. Required when any model
	// enables the cache.
	Embedding Embedding `yaml:"embedding"`
	ANN       ANN       `yaml:"ann"`
}

// ANN tunes the HNSW scan behind semantic lookups (see store.GetSemantic).
type ANN struct {
	// EFSearch is the candidate list size per scan; higher is slower and
	// more accurate. pgvector's default is 40.
	EFSearch int `yaml:"ef_search"`
	// MaxScanTuples bounds an iterative scan that keeps finding rows the
	// key/params filter rejects; past it the lookup is a miss. pgvector's
	// default is 20000.
	MaxScanTuples int `yaml:"max_scan_tuples"`
}

// Embedding names the model that turns requests into vectors.
type Embedding struct {
	// Provider must be a configured provider of type openai (the Anthropic
	// API has no embeddings endpoint).
	Provider string `yaml:"provider"`
	Model    string `yaml:"model"`
	// Dims must equal the cache table's vector column dimension; the
	// gateway checks that at startup. Changing it is a migration.
	Dims int `yaml:"dims"`
	// Timeout bounds one embedding call; past it the request bypasses the
	// semantic tier and is served from upstream.
	Timeout time.Duration `yaml:"timeout"`
	// MaxInputChars is the longest canonical message list that is embedded
	// (and therefore cached); longer requests bypass, never truncate.
	MaxInputChars int     `yaml:"max_input_chars"`
	Pricing       Pricing `yaml:"pricing"`
}

// Defaults are fallbacks applied to models and keys that don't set their own.
type Defaults struct {
	MaxTokens int `yaml:"max_tokens"`
	// RPM and TPM apply to API keys whose own limits are NULL.
	RPM int `yaml:"rpm"`
	TPM int `yaml:"tpm"`
}

// Retry tunes the per-request attempt loop. MaxAttempts is per target;
// the chain length bounds the total.
type Retry struct {
	MaxAttempts int `yaml:"max_attempts"`
	// BaseDelay and MaxDelay bound the full-jitter backoff:
	// rand(0, min(MaxDelay, BaseDelay·2^(n-1))) before the n-th retry.
	BaseDelay time.Duration `yaml:"base_delay"`
	MaxDelay  time.Duration `yaml:"max_delay"`
	// RetryAfterCap is the longest upstream Retry-After the gateway will
	// honor by waiting; above it, the request fails over instead.
	RetryAfterCap time.Duration `yaml:"retry_after_cap"`
}

// Breaker tunes the per-target circuit breaker.
type Breaker struct {
	// FailureThreshold consecutive failures open a target.
	FailureThreshold int `yaml:"failure_threshold"`
	// Cooldown is how long a target stays open before one probe is allowed.
	Cooldown time.Duration `yaml:"cooldown"`
}

// File is the shape of config.yaml.
type File struct {
	Defaults  Defaults   `yaml:"defaults"`
	Retry     Retry      `yaml:"retry"`
	Breaker   Breaker    `yaml:"breaker"`
	Cache     Cache      `yaml:"cache"`
	Providers []Provider `yaml:"providers"`
	Models    []Model    `yaml:"models"`
}

// Server holds operational settings sourced from the environment.
type Server struct {
	Addr         string
	DrainTimeout time.Duration
	// WriteTimeout bounds a single response write (one SSE event or one
	// JSON body), not the whole response. See sse.Writer.
	WriteTimeout time.Duration
	DatabaseURL  string
	DBMaxConns   int32
	// AdminAddr, when non-empty, is a second listener carrying pprof and
	// expvar. It is never the public address: profiles and process
	// internals are not something a client may ask for.
	AdminAddr string
	// BenchMetrics adds one per-request log line with microsecond timings
	// (total, upstream, overhead) for the Phase 7 harness. Off by default.
	BenchMetrics bool
}

// Config is the fully validated configuration.
type Config struct {
	Server    Server
	Defaults  Defaults
	Retry     Retry
	Breaker   Breaker
	Cache     Cache
	Providers map[string]Provider
	Models    map[string]Model
}

const (
	defaultAddr         = ":8080"
	defaultDrainTimeout = 10 * time.Second
	defaultWriteTimeout = 30 * time.Second
	defaultMaxTokens    = 1024
	defaultRPM          = 60
	defaultTPM          = 100_000
	// maxRateLimit keeps the limiter's integer refill arithmetic
	// (milliseconds × capacity) far from overflow.
	maxRateLimit          = 50_000_000
	defaultRequestTimeout = 60 * time.Second

	defaultRetryMaxAttempts   = 2
	defaultRetryBaseDelay     = 200 * time.Millisecond
	defaultRetryMaxDelay      = 2 * time.Second
	defaultRetryRetryAfterCap = 5 * time.Second
	defaultBreakerThreshold   = 5
	defaultBreakerCooldown    = 30 * time.Second

	defaultCacheLookupTimeout   = 200 * time.Millisecond
	defaultCacheWriteQueue      = 1024
	defaultCacheJanitorInterval = time.Minute
	defaultCacheTTL             = time.Hour
	// defaultCacheThreshold is provisional until scripts/eval-threshold has
	// been run against a real embedding model (Phase 6b).
	defaultCacheThreshold    = 0.95
	defaultEmbeddingTimeout  = 2 * time.Second
	defaultEmbeddingMaxInput = 32_000
	defaultANNEFSearch       = 40
	defaultANNMaxScanTuples  = 20_000
	// maxRetryAttempts keeps a misconfigured chain from hammering an
	// upstream for minutes on one client request.
	maxRetryAttempts = 10
)

// Load reads and validates config.yaml plus server settings from the
// environment. lookupEnv is injectable so tests don't mutate the process env.
func Load(path string, lookupEnv func(string) (string, bool)) (*Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("config: read %s: %w", path, err)
	}
	return Parse(raw, lookupEnv)
}

// Parse validates a raw YAML document. Every validation error is reported
// at once so a bad config is fixed in one round trip.
func Parse(raw []byte, lookupEnv func(string) (string, bool)) (*Config, error) {
	var f File
	dec := yaml.NewDecoder(strings.NewReader(string(raw)))
	dec.KnownFields(true)
	if err := dec.Decode(&f); err != nil {
		return nil, fmt.Errorf("config: parse yaml: %w", err)
	}

	var errs []error
	cfg := &Config{
		Defaults:  f.Defaults,
		Providers: make(map[string]Provider, len(f.Providers)),
		Models:    make(map[string]Model, len(f.Models)),
	}
	if cfg.Defaults.MaxTokens == 0 {
		cfg.Defaults.MaxTokens = defaultMaxTokens
	} else if cfg.Defaults.MaxTokens < 0 {
		errs = append(errs, errors.New("defaults.max_tokens must be positive"))
	}

	for _, l := range []struct {
		name string
		dst  *int
		def  int
	}{{"rpm", &cfg.Defaults.RPM, defaultRPM}, {"tpm", &cfg.Defaults.TPM, defaultTPM}} {
		switch {
		case *l.dst == 0:
			*l.dst = l.def
		case *l.dst < 0 || *l.dst > maxRateLimit:
			errs = append(errs, fmt.Errorf("defaults.%s must be between 1 and %d", l.name, maxRateLimit))
		}
	}

	cfg.Retry = f.Retry
	errs = append(errs, validateRetry(&cfg.Retry)...)
	cfg.Breaker = f.Breaker
	switch {
	case cfg.Breaker.FailureThreshold == 0:
		cfg.Breaker.FailureThreshold = defaultBreakerThreshold
	case cfg.Breaker.FailureThreshold < 0:
		errs = append(errs, errors.New("breaker.failure_threshold must be positive"))
	}
	switch {
	case cfg.Breaker.Cooldown == 0:
		cfg.Breaker.Cooldown = defaultBreakerCooldown
	case cfg.Breaker.Cooldown < 0:
		errs = append(errs, errors.New("breaker.cooldown must be positive"))
	}

	if len(f.Providers) == 0 {
		errs = append(errs, errors.New("at least one provider is required"))
	}
	for i, p := range f.Providers {
		where := fmt.Sprintf("providers[%d]", i)
		if p.Name == "" {
			errs = append(errs, fmt.Errorf("%s: name is required", where))
			continue
		}
		where = fmt.Sprintf("provider %q", p.Name)
		if _, dup := cfg.Providers[p.Name]; dup {
			errs = append(errs, fmt.Errorf("%s: duplicate name", where))
			continue
		}
		switch p.Type {
		case ProviderAnthropic:
		case "":
			errs = append(errs, fmt.Errorf("%s: type is required", where))
		case ProviderOpenAI:
		default:
			errs = append(errs, fmt.Errorf("%s: unknown type %q (supported: %s, %s)", where, p.Type, ProviderAnthropic, ProviderOpenAI))
		}
		if u, err := url.Parse(p.BaseURL); err != nil || u.Scheme == "" || u.Host == "" {
			errs = append(errs, fmt.Errorf("%s: base_url %q must be an absolute http(s) URL", where, p.BaseURL))
		}
		if p.APIKeyEnv == "" {
			errs = append(errs, fmt.Errorf("%s: api_key_env is required", where))
		} else if v, ok := lookupEnv(p.APIKeyEnv); !ok || v == "" {
			errs = append(errs, fmt.Errorf("%s: environment variable %s is not set", where, p.APIKeyEnv))
		} else {
			p.APIKey = v
		}
		if p.RequestTimeout == 0 {
			p.RequestTimeout = defaultRequestTimeout
		} else if p.RequestTimeout < 0 {
			errs = append(errs, fmt.Errorf("%s: request_timeout must be positive", where))
		}
		cfg.Providers[p.Name] = p
	}

	if len(f.Models) == 0 {
		errs = append(errs, errors.New("at least one model is required"))
	}
	anyCache := false
	for i, m := range f.Models {
		where := fmt.Sprintf("models[%d]", i)
		if m.Name == "" {
			errs = append(errs, fmt.Errorf("%s: name is required", where))
			continue
		}
		where = fmt.Sprintf("model %q", m.Name)
		if _, dup := cfg.Models[m.Name]; dup {
			errs = append(errs, fmt.Errorf("%s: duplicate name", where))
			continue
		}
		errs = append(errs, validateTargets(where, m.Targets, cfg.Providers)...)
		if m.DefaultMaxTokens < 0 {
			errs = append(errs, fmt.Errorf("%s: default_max_tokens must be positive", where))
		} else if m.DefaultMaxTokens == 0 {
			m.DefaultMaxTokens = cfg.Defaults.MaxTokens
		}
		errs = append(errs, validateModelCache(where, &m.Cache)...)
		if m.Cache.Enabled {
			anyCache = true
		}
		cfg.Models[m.Name] = m
	}
	cfg.Cache = f.Cache
	errs = append(errs, validateCache(&cfg.Cache, anyCache, cfg.Providers)...)

	srv, err := serverFromEnv(lookupEnv)
	if err != nil {
		errs = append(errs, err)
	}
	cfg.Server = srv

	if len(errs) > 0 {
		return nil, fmt.Errorf("config: %w", errors.Join(errs...))
	}
	return cfg, nil
}

// validateRetry fills defaults and rejects values the retry loop can't
// honor. MaxDelay ≥ BaseDelay so the cap never zeroes the backoff.
func validateRetry(r *Retry) []error {
	var errs []error
	switch {
	case r.MaxAttempts == 0:
		r.MaxAttempts = defaultRetryMaxAttempts
	case r.MaxAttempts < 1 || r.MaxAttempts > maxRetryAttempts:
		errs = append(errs, fmt.Errorf("retry.max_attempts must be between 1 and %d", maxRetryAttempts))
	}
	for _, d := range []struct {
		name string
		dst  *time.Duration
		def  time.Duration
	}{
		{"base_delay", &r.BaseDelay, defaultRetryBaseDelay},
		{"max_delay", &r.MaxDelay, defaultRetryMaxDelay},
		{"retry_after_cap", &r.RetryAfterCap, defaultRetryRetryAfterCap},
	} {
		switch {
		case *d.dst == 0:
			*d.dst = d.def
		case *d.dst < 0:
			errs = append(errs, fmt.Errorf("retry.%s must be positive", d.name))
		}
	}
	if r.MaxDelay < r.BaseDelay {
		errs = append(errs, fmt.Errorf("retry.max_delay (%s) must be at least retry.base_delay (%s)", r.MaxDelay, r.BaseDelay))
	}
	return errs
}

// validateModelCache fills a model's cache defaults.
func validateModelCache(where string, c *ModelCache) []error {
	var errs []error
	switch {
	case c.TTL == 0:
		c.TTL = defaultCacheTTL
	case c.TTL < 0:
		errs = append(errs, fmt.Errorf("%s: cache.ttl must be positive", where))
	}
	switch {
	case c.Threshold == 0:
		c.Threshold = defaultCacheThreshold
	case c.Threshold < 0 || c.Threshold > 1:
		errs = append(errs, fmt.Errorf("%s: cache.threshold must be in (0, 1]", where))
	}
	return errs
}

// validateCache fills the gateway-wide cache defaults. The embedding block
// is only required, and only validated, when some model enables caching,
// so a deployment that never caches doesn't have to describe an embedding
// provider it won't call.
func validateCache(c *Cache, required bool, providers map[string]Provider) []error {
	var errs []error
	for _, d := range []struct {
		name string
		dst  *time.Duration
		def  time.Duration
	}{
		{"lookup_timeout", &c.LookupTimeout, defaultCacheLookupTimeout},
		{"janitor_interval", &c.JanitorInterval, defaultCacheJanitorInterval},
		{"embedding.timeout", &c.Embedding.Timeout, defaultEmbeddingTimeout},
	} {
		switch {
		case *d.dst == 0:
			*d.dst = d.def
		case *d.dst < 0:
			errs = append(errs, fmt.Errorf("cache.%s must be positive", d.name))
		}
	}
	switch {
	case c.WriteQueue == 0:
		c.WriteQueue = defaultCacheWriteQueue
	case c.WriteQueue < 0:
		errs = append(errs, errors.New("cache.write_queue must be positive"))
	}
	for _, n := range []struct {
		name string
		dst  *int
		def  int
	}{
		{"embedding.max_input_chars", &c.Embedding.MaxInputChars, defaultEmbeddingMaxInput},
		{"ann.ef_search", &c.ANN.EFSearch, defaultANNEFSearch},
		{"ann.max_scan_tuples", &c.ANN.MaxScanTuples, defaultANNMaxScanTuples},
	} {
		switch {
		case *n.dst == 0:
			*n.dst = n.def
		case *n.dst < 0:
			errs = append(errs, fmt.Errorf("cache.%s must be positive", n.name))
		}
	}
	if !required {
		return errs
	}
	e := c.Embedding
	switch p, ok := providers[e.Provider]; {
	case e.Provider == "":
		errs = append(errs, errors.New("cache.embedding.provider is required when a model enables cache"))
	case !ok:
		errs = append(errs, fmt.Errorf("cache.embedding.provider %q is not defined", e.Provider))
	case p.Type != ProviderOpenAI:
		errs = append(errs, fmt.Errorf("cache.embedding.provider %q must be type %s (embeddings endpoint)", e.Provider, ProviderOpenAI))
	}
	if e.Model == "" {
		errs = append(errs, errors.New("cache.embedding.model is required when a model enables cache"))
	}
	if e.Dims <= 0 {
		errs = append(errs, errors.New("cache.embedding.dims must be positive"))
	}
	errs = append(errs, validatePricing("cache.embedding.pricing", e.Pricing)...)
	return errs
}

func validatePricing(where string, p Pricing) []error {
	var errs []error
	if p.InputPerMillionUSD < 0 || p.OutputPerMillionUSD < 0 {
		errs = append(errs, fmt.Errorf("%s: prices must not be negative", where))
	}
	return errs
}

// validateTargets checks a model's chain. "Same model" means the literal
// same upstream identifier: a target that names a different upstream_model
// than the primary must say so with cross_model, so a client can never be
// silently served a model it didn't ask for.
func validateTargets(where string, targets []Target, providers map[string]Provider) []error {
	var errs []error
	if len(targets) == 0 {
		return []error{fmt.Errorf("%s: at least one target is required", where)}
	}
	seen := make(map[[2]string]bool, len(targets))
	for i, t := range targets {
		twhere := fmt.Sprintf("%s: targets[%d]", where, i)
		if t.Provider == "" {
			errs = append(errs, fmt.Errorf("%s: provider is required", twhere))
		} else if _, ok := providers[t.Provider]; !ok {
			errs = append(errs, fmt.Errorf("%s: provider %q is not defined", twhere, t.Provider))
		}
		if t.UpstreamModel == "" {
			errs = append(errs, fmt.Errorf("%s: upstream_model is required", twhere))
		}
		errs = append(errs, validatePricing(twhere+": pricing", t.Pricing)...)
		key := [2]string{t.Provider, t.UpstreamModel}
		if seen[key] {
			errs = append(errs, fmt.Errorf("%s: duplicate target %s/%s", twhere, t.Provider, t.UpstreamModel))
		}
		seen[key] = true
		switch {
		case i == 0 && t.CrossModel:
			errs = append(errs, fmt.Errorf("%s: cross_model is not allowed on the primary target", twhere))
		case i > 0 && !t.CrossModel && t.UpstreamModel != targets[0].UpstreamModel:
			errs = append(errs, fmt.Errorf("%s: upstream_model %q differs from the primary %q; set cross_model: true to allow failover to a different model",
				twhere, t.UpstreamModel, targets[0].UpstreamModel))
		}
	}
	return errs
}

func serverFromEnv(lookupEnv func(string) (string, bool)) (Server, error) {
	s := Server{Addr: defaultAddr, DrainTimeout: defaultDrainTimeout, WriteTimeout: defaultWriteTimeout}
	if v, ok := lookupEnv("LLMGW_ADDR"); ok && v != "" {
		s.Addr = v
	}
	if v, ok := lookupEnv("LLMGW_DATABASE_URL"); ok && v != "" {
		s.DatabaseURL = v
	} else {
		return s, errors.New("LLMGW_DATABASE_URL is required")
	}
	if v, ok := lookupEnv("LLMGW_DB_MAX_CONNS"); ok && v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 {
			return s, fmt.Errorf("LLMGW_DB_MAX_CONNS %q must be a positive integer", v)
		}
		s.DBMaxConns = int32(n)
	}
	if v, ok := lookupEnv("LLMGW_ADMIN_ADDR"); ok && v != "" {
		s.AdminAddr = v
	}
	if v, ok := lookupEnv("LLMGW_BENCH_METRICS"); ok && v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return s, fmt.Errorf("LLMGW_BENCH_METRICS %q must be a boolean", v)
		}
		s.BenchMetrics = b
	}
	for _, d := range []struct {
		env string
		dst *time.Duration
	}{{"LLMGW_DRAIN_TIMEOUT", &s.DrainTimeout}, {"LLMGW_WRITE_TIMEOUT", &s.WriteTimeout}} {
		v, ok := lookupEnv(d.env)
		if !ok || v == "" {
			continue
		}
		dur, err := time.ParseDuration(v)
		if err != nil || dur <= 0 {
			return s, fmt.Errorf("%s %q must be a positive duration (e.g. 10s)", d.env, v)
		}
		*d.dst = dur
	}
	return s, nil
}

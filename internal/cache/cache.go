package cache

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"llmgw/internal/middleware"
	"llmgw/internal/openai"
	"llmgw/internal/provider"
)

// Entry is one stored response.
type Entry struct {
	ID          int64
	KeyID       int64
	Model       string
	ParamsHash  string
	RequestHash string
	Response    *openai.ChatResponse
	Usage       openai.Usage
	CreatedAt   time.Time
	ExpiresAt   time.Time
	HitCount    int
	// EmbeddingModel and Embedding are set together or not at all; an
	// entry without them is visible to the exact tier only.
	EmbeddingModel string
	Embedding      []float32
}

// SemanticQuery is a nearest-neighbour lookup scoped to one key and one
// exact parameter set. Only entries embedded by EmbeddingModel are
// candidates, so vectors from different models are never compared.
type SemanticQuery struct {
	KeyID          int64
	Model          string
	ParamsHash     string
	EmbeddingModel string
	Vector         []float32
	Now            time.Time
	// EFSearch and MaxScanTuples tune the HNSW scan (see store.GetSemantic).
	EFSearch      int
	MaxScanTuples int
}

// Store is the persistence the cache needs; *store.Store implements it.
// Every method takes now from the caller so expiry follows the injected
// clock, never the database's.
type Store interface {
	GetExact(ctx context.Context, keyID int64, requestHash string, now time.Time) (*Entry, error)
	// GetSemantic returns the nearest live candidate and its cosine
	// similarity, or nil. The threshold is applied by the caller.
	GetSemantic(ctx context.Context, q SemanticQuery) (*Entry, float64, error)
	PutEntry(ctx context.Context, e Entry) error
	IncrementHits(ctx context.Context, id int64) error
	DeleteExpired(ctx context.Context, now time.Time, limit int) (int, error)
}

// Tier is the lookup outcome as the client sees it in x-llmgw-cache.
type Tier string

const (
	ExactHit    Tier = "exact-hit"
	SemanticHit Tier = "semantic-hit"
	Miss        Tier = "miss"
	Bypass      Tier = "bypass"
)

// Result is what Lookup found. On a hit Entry is set; on a miss Key is
// set so the handler can write the entry afterwards without re-hashing;
// on a bypass Reason says why. Embedding is whatever the semantic tier
// computed (on a miss, the vector the write reuses; on any outcome, the
// tokens the key is billed for).
type Result struct {
	Tier       Tier
	Reason     string
	Key        Key
	Entry      *Entry
	Similarity float64
	Embedding  provider.Embedding
	// EmbedLatency is how long the embedding call took, zero when none was
	// made. The gateway counts it as upstream time: it is a network call to
	// a provider, not work the gateway did, and attributing it to gateway
	// overhead would make the semantic tier look like a gateway cost.
	EmbedLatency time.Duration
}

// Hit reports whether the request can be served from Result.Entry.
func (r Result) Hit() bool { return r.Tier == ExactHit || r.Tier == SemanticHit }

// Options configure a Cache.
type Options struct {
	Store  Store
	Now    func() time.Time
	Logger *slog.Logger
	// Metrics receives the counters; nil builds an unpublished set.
	Metrics *Metrics
	// LookupTimeout bounds one store lookup.
	LookupTimeout time.Duration
	// QueueSize bounds pending async writes; a full queue drops the write.
	QueueSize int
	// JanitorInterval is the sweep period; SweepBatch rows per DELETE.
	JanitorInterval time.Duration
	SweepBatch      int
	// MaxInputChars is the embedding input limit (see Eligible).
	MaxInputChars int
	// Embedder enables the semantic tier; nil leaves only the exact tier.
	Embedder         provider.Embedder
	EmbeddingModel   string
	Dims             int
	EmbeddingTimeout time.Duration
	EFSearch         int
	MaxScanTuples    int
}

const (
	defaultLookupTimeout   = 200 * time.Millisecond
	defaultQueueSize       = 1024
	defaultJanitorInterval = time.Minute
	defaultSweepBatch      = 1000
	defaultMaxInputChars   = 32_000
	defaultEmbedTimeout    = 2 * time.Second
	// writeTimeout bounds one queued write; the request it belongs to is
	// long gone, so this is the only deadline it has.
	writeTimeout = 5 * time.Second
	// drainTimeout is how long Run keeps writing queued entries after
	// its context is cancelled.
	drainTimeout = 5 * time.Second
)

// Cache is the two-tier response cache. A nil *Cache is valid and treats
// every request as bypass (disabled), so a gateway without a cache
// configured needs no special casing.
type Cache struct {
	store   Store
	now     func() time.Time
	logger  *slog.Logger
	metrics *Metrics
	opts    Options
	queue   chan job
}

// New builds a Cache. Run must be started for writes to happen.
func New(opts Options) *Cache {
	if opts.LookupTimeout <= 0 {
		opts.LookupTimeout = defaultLookupTimeout
	}
	if opts.QueueSize <= 0 {
		opts.QueueSize = defaultQueueSize
	}
	if opts.JanitorInterval <= 0 {
		opts.JanitorInterval = defaultJanitorInterval
	}
	if opts.SweepBatch <= 0 {
		opts.SweepBatch = defaultSweepBatch
	}
	if opts.MaxInputChars <= 0 {
		opts.MaxInputChars = defaultMaxInputChars
	}
	if opts.EmbeddingTimeout <= 0 {
		opts.EmbeddingTimeout = defaultEmbedTimeout
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.DiscardHandler)
	}
	if opts.Metrics == nil {
		opts.Metrics = NewMetrics()
	}
	return &Cache{
		store: opts.Store, now: opts.Now, logger: opts.Logger, metrics: opts.Metrics, opts: opts,
		queue: make(chan job, opts.QueueSize),
	}
}

// Metrics returns the cache's counters.
func (c *Cache) Metrics() *Metrics {
	if c == nil {
		return nil
	}
	return c.metrics
}

// Lookup decides eligibility and consults the tiers in order: exact,
// then (if an Embedder is configured) semantic. It never fails: a store
// or embedding error or timeout becomes a bypass, logged and counted,
// and the caller serves from upstream. keyID scopes every query; an
// entry written under another key is invisible.
func (c *Cache) Lookup(ctx context.Context, keyID int64, req *openai.ChatRequest, policy Policy, header string) Result {
	if c == nil {
		return Result{Tier: Bypass, Reason: ReasonDisabled}
	}
	if reason := Eligible(LookupInput{Req: req, Policy: policy, Header: header, MaxInputChars: c.opts.MaxInputChars}); reason != "" {
		c.metrics.addBypass(reason)
		return Result{Tier: Bypass, Reason: reason}
	}
	key := KeyFor(req)
	lctx, cancel := context.WithTimeout(ctx, c.opts.LookupTimeout)
	defer cancel()
	e, err := c.store.GetExact(lctx, keyID, key.RequestHash, c.now())
	if err != nil {
		return c.bypass(ctx, ReasonStoreError, key, "cache lookup failed, bypassing", err)
	}
	if e != nil {
		c.metrics.add(MetricExactHits)
		c.enqueue(ctx, job{hitID: e.ID})
		return Result{Tier: ExactHit, Key: key, Entry: e}
	}
	if c.opts.Embedder == nil {
		c.metrics.add(MetricMisses)
		return Result{Tier: Miss, Key: key}
	}

	// Semantic tier. The embedding call gets its own short deadline: it
	// is a paid network hop on the request path, and an embedding
	// provider that is slow must not make the gateway slow.
	ectx, ecancel := context.WithTimeout(ctx, c.opts.EmbeddingTimeout)
	// time.Now, not the injected clock: this is a wall-clock measurement of
	// a network call, and the injected clock exists so expiry follows a
	// test's fake time, which would make a "duration" meaningless.
	embStart := time.Now()
	emb, err := c.opts.Embedder.Embed(ectx, c.opts.EmbeddingModel, EmbeddingInput(req), c.opts.Dims)
	embLatency := time.Since(embStart)
	ecancel()
	if err == nil && len(emb.Vector) != c.opts.Dims {
		err = fmt.Errorf("embedding has %d dimensions, want %d", len(emb.Vector), c.opts.Dims)
	}
	if err != nil {
		c.metrics.add(MetricEmbeddingErrors)
		r := c.bypass(ctx, ReasonEmbeddingError, key, "embedding failed, bypassing", err)
		r.Embedding.Tokens, r.EmbedLatency = emb.Tokens, embLatency
		return r
	}
	sctx, scancel := context.WithTimeout(ctx, c.opts.LookupTimeout)
	defer scancel()
	cand, sim, err := c.store.GetSemantic(sctx, SemanticQuery{
		KeyID: keyID, Model: req.Model, ParamsHash: key.ParamsHash, EmbeddingModel: c.opts.EmbeddingModel,
		Vector: emb.Vector, Now: c.now(), EFSearch: c.opts.EFSearch, MaxScanTuples: c.opts.MaxScanTuples,
	})
	if err != nil {
		r := c.bypass(ctx, ReasonStoreError, key, "cache semantic lookup failed, bypassing", err)
		r.Embedding, r.EmbedLatency = emb, embLatency
		return r
	}
	if cand != nil && sim >= policy.Threshold {
		c.metrics.add(MetricSemanticHits)
		c.enqueue(ctx, job{hitID: cand.ID})
		return Result{Tier: SemanticHit, Key: key, Entry: cand, Similarity: sim, Embedding: emb, EmbedLatency: embLatency}
	}
	c.metrics.add(MetricMisses)
	return Result{Tier: Miss, Key: key, Embedding: emb, EmbedLatency: embLatency}
}

func (c *Cache) bypass(ctx context.Context, reason string, key Key, msg string, err error) Result {
	c.logger.WarnContext(ctx, msg, slog.String("reason", reason), slog.String("err", err.Error()))
	c.metrics.addBypass(reason)
	return Result{Tier: Bypass, Reason: reason, Key: key}
}

// Put queues an entry for writing. It returns immediately; the write
// happens on Run's worker, and a failure is logged and counted, never
// surfaced to the client whose response is already on the wire.
func (c *Cache) Put(ctx context.Context, e Entry) {
	if c == nil {
		return
	}
	c.enqueue(ctx, job{entry: &e})
}

// job is one unit of deferred store work: an entry to upsert, or a hit
// to count. requestID rides along for the log line.
type job struct {
	entry     *Entry
	hitID     int64
	requestID string
}

// enqueue is a non-blocking send: the select's default branch runs when
// the buffered channel is full, so a slow database can never back up
// into request handling.
func (c *Cache) enqueue(ctx context.Context, j job) {
	j.requestID = middleware.RequestIDFrom(ctx)
	select {
	case c.queue <- j:
	default:
		c.metrics.add(MetricWriteDrops)
		c.logger.WarnContext(ctx, "cache write queue full, dropping", slog.Int("queue", c.opts.QueueSize))
	}
}

// Run owns the cache's two goroutines, the write worker and the expiry
// janitor, and returns only when both have exited after ctx is cancelled.
// The caller (main) starts it before the HTTP server and cancels it after
// the server has drained, so a response completed during drain still
// gets its write.
func (c *Cache) Run(ctx context.Context) {
	if c == nil {
		return
	}
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		c.worker(ctx)
	}()
	go func() {
		defer wg.Done()
		c.janitor(ctx)
	}()
	wg.Wait()
}

// worker performs queued writes one at a time. After cancellation it
// keeps draining what is already queued, on one shared deadline, then
// exits. When ctx is already done, select picks between the two ready
// cases at random, so a job taken on the queue branch after cancellation
// is handed to drain rather than run (or dropped) on the dead context.
func (c *Cache) worker(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			c.drain(nil)
			return
		case j := <-c.queue:
			if ctx.Err() != nil {
				c.drain(&j)
				return
			}
			// WithoutCancel: a write in flight when shutdown starts
			// finishes on its own timeout instead of failing halfway.
			c.do(context.WithoutCancel(ctx), j)
		}
	}
}

// drain writes first (if any) and whatever is still queued, all under
// drainTimeout, then returns; the default case fires once the queue is
// empty.
func (c *Cache) drain(first *job) {
	dctx, cancel := context.WithTimeout(context.Background(), drainTimeout)
	defer cancel()
	if first != nil {
		c.do(dctx, *first)
	}
	for {
		select {
		case j := <-c.queue:
			c.do(dctx, j)
		default:
			return
		}
	}
}

// do runs one job on its own deadline.
func (c *Cache) do(ctx context.Context, j job) {
	jctx, cancel := context.WithTimeout(ctx, writeTimeout)
	defer cancel()
	var err error
	what := "cache write"
	switch {
	case j.entry != nil:
		err = c.store.PutEntry(jctx, *j.entry)
	case j.hitID != 0:
		what = "cache hit count"
		err = c.store.IncrementHits(jctx, j.hitID)
	}
	if err != nil {
		c.metrics.add(MetricWriteErrors)
		c.logger.Warn(what+" failed", slog.String("request_id", j.requestID), slog.String("err", err.Error()))
	}
}

// janitor deletes expired rows in batches on a ticker. The select waits
// on two channels at once: the ticker's, and ctx.Done(), which is what
// lets a shutdown interrupt the wait instead of running out the interval.
// A sweep that is mid-batch finishes that batch (the DELETE has its own
// timeout) and then sees ctx.Err() and stops.
func (c *Cache) janitor(ctx context.Context) {
	t := time.NewTicker(c.opts.JanitorInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			c.sweep(ctx)
		}
	}
}

// sweep deletes expired rows until a batch comes back short.
func (c *Cache) sweep(ctx context.Context) int {
	total := 0
	for ctx.Err() == nil {
		sctx, cancel := context.WithTimeout(ctx, writeTimeout)
		n, err := c.store.DeleteExpired(sctx, c.now(), c.opts.SweepBatch)
		cancel()
		if err != nil {
			c.logger.Warn("cache sweep failed", slog.String("err", err.Error()))
			return total
		}
		total += n
		if n < c.opts.SweepBatch {
			break
		}
	}
	if total > 0 {
		c.logger.Info("cache sweep", slog.Int("deleted", total))
	}
	return total
}

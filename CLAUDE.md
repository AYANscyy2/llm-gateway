# llmgw — OpenAI-compatible LLM gateway in Go

Portfolio project demonstrating backend systems work. Correctness and
measurability > feature count. Every claim in the README must be backed by a
test or a benchmark run committed to the repo.

## About me
Strong in TypeScript/Next.js/Postgres. Newer to Go: I read it fine, haven't
shipped a concurrent Go service. When a Go idiom first appears (goroutine
lifecycle, context cancellation, channel vs mutex, io.Reader composition,
http.Flusher, errgroup-style patterns), explain it in 2–4 sentences in chat and
leave a short comment in code only where it's non-obvious. Don't simplify the
architecture for me.

## Stack
- Go 1.23+, stdlib-first. `net/http` with `http.ServeMux` method routing, no framework.
- Logging: `log/slog`, JSON handler. request_id on every line via context.
- Postgres 16 + pgvector. Config: env vars + `config.yaml` for providers/models.
- Pre-approved deps:
  - `github.com/jackc/pgx/v5`: pooling, native types; lib/pq is in maintenance mode
  - `github.com/pgvector/pgvector-go`: vector type for pgx
  - `gopkg.in/yaml.v3`: no stdlib YAML
- Any other dependency (including test-only ones): stop, justify it in one
  paragraph versus the stdlib alternative, and wait for approval.
- Migrations: plain SQL files via `embed`, applied at startup. No migration framework.

## Workflow (strict)
1. Work on the current phase only. Do not create files or scaffolding for later phases.
2. Before writing code for a phase, output:
   - Package/file changes (tree + one line per package)
   - The key design decision and the alternative you rejected (3–4 sentences)
   - Acceptance criteria as a checklist
   - Planned test cases (table-driven where it fits)
   Then STOP and wait for my go-ahead.
3. After approval: implement with tests in the same change, run verification,
   append the decision to `docs/DECISIONS.md` (context / decision / rejected
   alternative / consequences), and commit with a conventional commit message.
4. If a phase is too big for one reviewable change, propose a split before starting.
5. Push back if I ask for something that makes the system worse. Say why.
6. When something is genuinely hard, say so explicitly. Don't paper over it.

## Verification (must pass before claiming a phase is done)
    gofmt -l .                         # must print nothing
    go vet ./...
    go test -race -count=1 ./...       # unit only
    ./scripts/integration.sh           # starts compose postgres, runs -tags=integration
    docker compose up --build -d && ./scripts/smoke.sh
(`make verify` runs all of the above.) Paste the actual output. Never claim
tests pass without running them. Tests that need Postgres live behind
`//go:build integration` and t.Fatal when LLMGW_TEST_DATABASE_URL is unset;
they never skip.

## Code rules
- No TODOs, stubs, commented-out code, or panics for control flow.
- `context.Context` is the first param. Never store it in a struct.
- Every goroutine has a clear owner and exit condition. Tests must show no
  leaked goroutines (propose a mechanism; a test-only dep counts as a dep).
- Wrap errors with `%w`. Classify upstream errors with sentinel/typed errors
  (retryable vs not). Clients always get OpenAI-shaped error JSON.
- No global mutable state. Config and dependencies are passed explicitly.
- Outbound HTTP: never use `http.Client.Timeout` on streaming paths (it kills
  long streams). Use per-request context deadlines + Transport
  `ResponseHeaderTimeout`.
- API keys are stored hashed (SHA-256), never plaintext. Never log keys or prompts.

## Mock provider (`cmd/mockprovider`)
Separate binary. Speaks OpenAI and Anthropic wire formats. Behavior is
controlled per request (header or query) so tests are deterministic:
fixed latency, time-to-first-token, inter-chunk delay, output token count,
forced status (429/500/503), fail-after-N-chunks, and later a deterministic
embeddings endpoint (hash-seeded vectors, so similarity tests are reproducible).
Grow it per phase; each phase adds only the behaviors that phase's tests need.

## Known hard problems (decide explicitly when we reach them)
- Streaming token counting: prefer provider-reported usage (OpenAI
  `stream_options.include_usage`, Anthropic `message_start`/`message_delta`
  usage). Any fallback estimate is stored flagged as estimated.
- TPM rate limiting: output tokens are unknown upfront. Reserve based on
  max_tokens (or a configured default), reconcile after completion.
- Retry commit point: once any byte (including status/headers) reaches the
  client, no retry. Decide whether to delay writing headers until the first
  successful upstream event, to keep pre-first-token failover possible.
- Semantic cache: must be scoped per API key (otherwise cross-tenant leakage).
  The cache key includes model + sampling params. Decide the policy for
  temperature > 0 and how cached responses are served on streaming requests.
- Graceful shutdown: `Server.Shutdown` waits on active handlers. Needs a drain
  deadline, after which in-flight upstream requests are cancelled.

## Benchmarks (Phase 7)
- Added latency = gateway p50/p95/p99 minus direct-to-mock at identical mock
  latency, same machine.
- Record hardware, Go version, concurrency, and mock settings with results.
- README numbers come only from a committed script run, never estimates.

## Definition of done (project)
`docker compose up` works with no manual steps. README has real benchmark
numbers, an architecture diagram (Mermaid), and a "what I'd do differently at
scale" section.

## Approved decisions
(Append the package layout and key decisions here once approved.)
### Phase 1 (approved 2026-09-21)
Layout: `cmd/{llmgw,mockprovider}`, `internal/{config,openai,provider,provider/anthropic,gateway,middleware,server,mockprovider,testutil}`.
Canonical internal type = OpenAI wire shape; adapters translate at the edge.
Unsupported params → 400, never dropped. Upstream errors mapped in one place
(`gateway.writeProviderError`), never proxied verbatim. Leak check is stdlib
(`testutil.NoLeaks`). Shutdown = drain, then cancel in-flight via BaseContext.
Details: docs/DECISIONS.md #1–#5.

### Phase 2 (approved 2026-09-21)
`internal/sse` (reader/writer). Streaming = synchronous pull loop in the
handler goroutine, no producer goroutine. Commit point = SSE headers
written; before → JSON error, after → error event without `[DONE]`. No
`WriteTimeout`; rolling per-write deadline via `ResponseController`.
Details: docs/DECISIONS.md #6–#8.

### Phase 3 (approved 2026-09-21)
`internal/{store,auth,usage}`; `llmgw keys create`. Usage row written sync
after the response on `context.WithoutCancel`; provider token counts, else
`usage_source='estimated'`. Keys SHA-256 hashed, one lookup per request, no
cache. Store tests are `-tags=integration` (`scripts/integration.sh`). Details: DECISIONS #9–#11.

### Phase 4 (approved 2026-09-21)
`internal/ratelimit`: per-key bucket with two gauges under one mutex,
lazy integer refill, reserve (`est_input + max_tokens`) then reconcile
once in `gateway.record`; overrun = debt floored at -cap. Plain mutex+map
index, benchmarks committed; janitor `Run(ctx)` owned by main. Limits in
`api_keys` (NULL → config defaults), read per request, no cache. 429 with
`Retry-After` + `x-ratelimit-*`; oversized → 400. Single replica; Redis
GCRA is the multi-replica plan. Details: DECISIONS #14–#17.

### Phase 5a (approved 2026-09-22)
`internal/provider/openaicompat` (OpenAI-compatible upstream, rename not
translation; forces `include_usage` upstream). Shared
`provider.{ClassifyTransportError,ParseRetryAfter,IdleTimer}`;
`UpstreamError.RetryAfter`. `models[].targets` ordered chain; a target
with a different `upstream_model` must set `cross_model: true` and then
reports it in `model`. Adapters echo `req.Model`; the gateway clones the
request per attempt with the served name. `x-llmgw-provider` /
`x-llmgw-attempts` on every response. Only `targets[0]` dispatched until
5b (retry/failover/commit point) and 5c (breaker). Details: DECISIONS
#18–#19.

### Phase 5b (approved 2026-09-22)
`provider.Classify` → retry-same / failover-only / fatal (table in
DECISIONS #20). `internal/retry`: per-target `max_attempts`, full-jitter
backoff, Retry-After honored up to `retry_after_cap` else fail over,
`Sleeper` injected (select on ctx.Done + timer). `gateway.attempt` loop
shared by JSON and stream paths; reservation taken once before it.
Stream commit point = first content-bearing chunk, one chunk held, then
WriteHeader; after that no retry ever. `usage_events.attempts` +
`attempt_log JSONB` (outcome tokens, never message text). Mock: scripts
by model (`/mock/scripts`, `/mock/calls`), `X-Mock-Retry-After`,
`X-Mock-Drop`. Timed-out requests may double-bill: accepted. Details:
DECISIONS #20–#22.

### Phase 5c (approved 2026-09-22)
`internal/breaker`: per `(provider, upstream_model)`, consecutive-failure
threshold → Open → cooldown → one half-open probe; `Allow` then exactly
one of `Success`/`Failure`/`Cancel`. Fatal-class (non-cancel) errors
count as success (target answered). `attempt` skips open targets (not
counted as attempts), all open → 503 `all_upstreams_unavailable` +
`Retry-After`. Transitions logged. `Deps.Now` is the breakers' clock.
Details: DECISIONS #23.

### Phase 6a (approved 2026-09-22)
`internal/cache`: exact tier (SHA-256 of canonical params+messages) on
`(key_id, request_hash)`, no embedding; semantic tier deferred to 6b.
Pipeline auth → limit → cache → attempt; hit refunds TPM, keeps RPM;
cache never fails a request (bypass + reason + expvar). Eligibility as
two tables (`Eligible`/`Writable`); `tools` etc. still rejected so no
tool opt-in. Writes via bounded queue + one worker, janitor on ticker,
both owned by `Cache.Run` started from main. Pricing per target in
nano-USD; `usage_events` gains cache_result/cost/saved_cost columns.
Migration 0004 creates the full table incl. `vector(1536)` + HNSW; dims
checked at startup. Details: DECISIONS #24–#27.

### Phase 6b (approved 2026-09-22)
Semantic tier: `provider.Embedder` (openaicompat `/v1/embeddings`,
sends `dimensions`), embed once per exact miss under its own timeout,
vector reused for the write. `store.GetSemantic`: read-only tx,
`set_config` of `hnsw.iterative_scan=relaxed_order` / `ef_search` /
`max_scan_tuples` (`cache.ann`), threshold applied in Go. pgvector-go
(+ `/pgx` submodule) binary codec via `AfterConnect`, tolerant of a
pre-migration DB; `Migrate` resets the pool. Shared
`provider.ValidateRequest` runs before lookup (bypass
`invalid_request`). Mock `/v1/embeddings` with `@group=`/`@dist=`
geometry. `scripts/eval-threshold` (manual, needs a key); default
threshold 0.95 is provisional. Details: DECISIONS #28–#30.

### Phase 7a-i (approved 2026-09-23)
`cmd/loadgen` (stdlib): open-loop generator, latency from the intended
send time, sleep-then-spin scheduling, exact percentiles, 3 reps with
spread, runs marked invalid (lag p99 > 2ms, in-flight overflow) rather
than dropped. Added latency measured twice: external difference of
percentiles, plus the paired `overhead_us` the gateway logs under
`LLMGW_BENCH_METRICS` (handler time − upstream − retry backoff; embedding
counts as upstream, Postgres as overhead). pprof/expvar on
`LLMGW_ADMIN_ADDR`, loopback only. Mock gains persistent per-model
defaults; `config.bench.yaml` + `docker-compose.bench.yml` pin whole
physical cores; `scripts/bench.sh` → `results/*.json` → `RESULTS.md`.
benchstat skipped. Details: DECISIONS #31–#33.

### Phase 7a-ii + 7b (2026-09-27)
Benchmarks run and committed (`results/*.json` → `RESULTS.md`); README with
Mermaid architecture, per-feature design summaries linking DECISIONS,
methodology-first benchmark tables, honest limitations, at-scale section,
and the fresh-clone definition-of-done transcript. Measurement fixes forced
by the runs: per-repetition validity excluded from medians; prompts
namespaced per repetition (repeats were replaying each other's cache);
`cache_entries` row count recorded and rendered beside every cache number.
Findings: added latency 1.4ms p50 external / 973µs paired internal, mostly
the synchronous usage write; no saturation point found (4337 req/s vs the
mock's 4837); semantic lookup never reaches its HNSW index (seq scan 28ms vs
index 2ms), so that tier's capacity is a few thousand rows and the Zipf
hit-rate scenario is blocked. Details: DECISIONS #34–#35.

### Phase 8 (2026-09-28)
CI on GitHub Actions: `lint` / `unit` / `fuzz` / `integration` (pgvector
service container) / `compose` (`docker compose up` + `smoke.sh`), all
invoking the committed scripts; `scripts/integration.sh` starts compose
only when `LLMGW_TEST_DATABASE_URL` is unset. `scripts/gotest.sh` parses
`go test -json` and fails on any skipped test. Dockerfile pinned to Go
1.25 to match `go.mod`. golangci-lint (errcheck, govet, staticcheck,
ineffassign) as a pinned binary, never a module dep; one justified
`nolint` in the repo. `middleware.Recover`: uncommitted → 500 in the
OpenAI envelope, committed → `http.ErrAbortHandler`; `AccessLog` now logs
from a defer. Three fuzz targets (SSE reader, SSE write/read round trip,
OpenAI decode), 30s each in CI. The round-trip target found a real bug:
`sse.Writer.Send` corrupted any payload containing a newline; now encoded
as multiple `data:` lines, `\r` rejected. Details: DECISIONS #37–#39.

### Phase 8b (2026-09-28)
`/debug/vars` moved off the public listener to `LLMGW_ADMIN_ADDR`
(DECISIONS #40). DECISIONS #35 re-investigated: the sequential scan is
real and replicates, but its recorded cause was wrong. The planner
prices the `ORDER BY embedding <=> $1 LIMIT 1` path as if it returns
every matching row, so *row width* decides the plan; `REINDEX`,
`cosine_distance COST 100`, `iterative_scan=off`, CTE/subquery rewrites
and `SET STORAGE EXTERNAL` all fail to move it. Migration 0005 moves
`response`/`usage` to `cache_payloads` (rewrite forced in-migration,
since `DROP COLUMN` leaves the bytes behind). Lookup 26.9ms → 1.9ms,
tier p50 376.7 → 198.8ms at 50/s and 704.2 → 379.2ms at 200/s, writes
~2% slower. A second bottleneck remains (122.8ms internal vs a 1.9ms
lookup) and is recorded as open, not fixed. Details: DECISIONS #41.

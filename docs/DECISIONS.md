# Decisions

Append-only. One entry per phase-level decision: context / decision /
rejected alternative / consequences.

## 1. Canonical internal format is the OpenAI wire shape (Phase 1)

**Context.** The gateway exposes an OpenAI-compatible API and must translate
to provider-native formats (Anthropic first). Something has to be the
in-memory representation between the HTTP handler and the provider adapter.

**Decision.** `provider.Provider` takes `*openai.ChatRequest` and returns
`*openai.ChatResponse`. Each adapter owns translation to/from its own wire
format at the edge. The gateway applies model-level defaults (max_tokens)
before dispatch; adapters see a complete request.

**Rejected.** A provider-neutral internal model with two translation hops
(OpenAI → internal → Anthropic). Correct if we ever expose a second public
API; we don't, so the extra hop only doubles the places a parameter can be
silently dropped.

**Consequences.** Concepts OpenAI can't express are surfaced via model
config, not by widening the internal type. Adding an OpenAI-format upstream
later is a near-passthrough adapter.

## 2. Unsupported parameters are rejected, not dropped (Phase 1)

**Context.** Clients send `tools`, `response_format`, `logprobs`, etc.
Silently dropping them produces wrong answers that look right.

**Decision.** `openai.DecodeChatRequest` records every unknown top-level
field; the adapter turns the first one into `*provider.UnsupportedParamError`
→ 400 with `param` and `code: unsupported_parameter`. `n != 1`, `stream`,
and tool/function roles are rejected the same way in Phase 1.

**Rejected.** `json.Decoder.DisallowUnknownFields`: rejects at decode time
with an unstructured message and no `param`, and can't distinguish "unknown"
from "known but unsupported here".

**Consequences.** Support for each parameter is an explicit change with a
test. Phase 2 lifts the `stream` rejection.

## 3. Upstream errors never leak status codes verbatim (Phase 1)

**Context.** An upstream 401 is *our* credential problem, an upstream 400
is *our* translation bug; neither is the client's fault.

**Decision.** `gateway.writeProviderError` is the only mapping point:
429 → 429 `rate_limit_error`; 401/403 → 500; 400 → 502
`upstream_bad_request`; other 4xx/5xx/529 → 502; deadline → 504
`timeout_error`; connect failure → 502 `upstream_unavailable`. Upstream
message text goes to the log line, not the client.

**Rejected.** Proxying the upstream status and body. Leaks provider
identity and credential errors, and gives the client a status it can't act
on.

**Consequences.** Retryability (`provider.IsRetryable`) is classified now
and logged; Phase 2+ uses it for failover.

## 4. Goroutine-leak check via `runtime.Stack` diff, no dependency (Phase 1)

**Context.** Every goroutine needs a proven exit; tests must show it.

**Decision.** `testutil.NoLeaks(t)` snapshots goroutine IDs at test start
and, in cleanup, polls up to 2s for the set to return to baseline, ignoring
runtime/testing/`http.Transport` keep-alive goroutines.

**Rejected.** `go.uber.org/goleak`. Same mechanism with better filtering; not
worth a dependency until the stdlib version proves noisy.

**Consequences.** Transport idle-connection goroutines are explicitly
ignored (bounded, owned by the shared transport). If a test needs to prove
*those* exit, call `CloseIdleConnections` explicitly, as the server tests do.

## 5. Shutdown: drain, then cancel in-flight via BaseContext (Phase 1)

**Context.** `http.Server.Shutdown` waits for handlers indefinitely unless
its context expires, and expiring it doesn't stop the handlers.

**Decision.** `server.Run` derives every request context from one
cancellable base context. On SIGTERM: `Shutdown` with the drain timeout; if
it expires, cancel the base context (which cancels in-flight upstream calls)
and `Close`.

**Rejected.** Relying on `Shutdown` alone. After the deadline the process
would exit with handlers mid-upstream-call and no cancellation reaching the
provider.

**Consequences.** Cancelled handlers see `context.Canceled` and answer 499
`request_cancelled`; the mapping is distinct from upstream failures.

## 6. Streaming is a synchronous pull loop in the handler goroutine (Phase 2)

**Context.** Anthropic SSE must become OpenAI chunk SSE with no buffering,
correct backpressure, and cancellation in both directions.

**Decision.** `provider.Stream.Next()` reads one upstream event and returns
the translated chunk; `gateway.streamCompletion` loops `Next → Send →
flush` on the handler's own goroutine. Both blocking calls (upstream body
read, client write) share `r.Context()`, so a client disconnect cancels
the upstream read and a stalled client stops us reading upstream. One
goroutine per stream, owned by net/http.

**Rejected.** Producer goroutine + channel (or `io.Pipe`). It adds a
buffer (violating "no buffering"), a second cancellation path to avoid
leaking the producer, and a race between reader and writer errors. The one
case it earns its keep, pre-first-token failover, is Phase 5 and can live
inside the provider's `Stream` without touching the loop.

**Consequences.** Per-stream idle timeout is the provider's
`request_timeout` re-armed on every event (`time.AfterFunc` cancelling the
stream context). Translation state (id, usage, pending usage chunk) lives
in the `stream` struct, not in the handler.

## 7. Error timing defines the commit point (Phase 2)

**Context.** Once a 200 and SSE headers are on the wire the status can't
change, but the client still needs to know the stream failed.

**Decision.** `Stream()` returns only after the upstream status is known.
A non-2xx there is an ordinary provider error → JSON body with the Phase 1
status mapping. After `sse.Writer.WriteHeader` (the commit point), any
failure emits one `data: {"error":{...}}` event and closes the connection
**without** `data: [DONE]`. Clients distinguish completion (`[DONE]`),
failure (error event), and network cut (neither).

**Rejected.** Delaying headers until the first content delta. It would
widen the retryable window (Phase 5) at the cost of TTFT and a more
complex handler; revisit when failover exists, the loop shape allows it.

**Consequences.** Phase 5 retries are legal only before the commit point.
Retryability is classified today (`provider.IsRetryable`, `StreamError`).

## 8. No server WriteTimeout; per-write deadlines via ResponseController (Phase 2)

**Context.** `http.Server.WriteTimeout` is one deadline from the end of
request headers; any stream longer than it dies mid-flight.

**Decision.** Leave `WriteTimeout` unset. `sse.Writer.Send` calls
`ResponseController.SetWriteDeadline(now + LLMGW_WRITE_TIMEOUT)` before
every event, so a client that stops reading is cut after one timeout while
a healthy stream runs indefinitely. `ReadHeaderTimeout` and the transport's
`ResponseHeaderTimeout` remain.

**Rejected.** A very large `WriteTimeout`. Still a cliff, and it silently
caps the maximum stream length.

**Consequences.** Non-streaming responses inherit no write deadline;
they're a single small write and the drain timeout bounds them.

## 9. Usage rows are written synchronously, after the response, on a detached context (Phase 3)

**Context.** Every request that reached a provider must leave one
`usage_events` row, including streams the client abandoned and requests
in flight during shutdown.

**Decision.** The handler writes the row after the last byte of the
response (JSON body or `[DONE]`/error event) using
`context.WithoutCancel(r.Context())` plus a 5s timeout. Still being inside
the handler means `server.Run`'s drain covers the write. `WithoutCancel`
keeps the request's values (request_id in the log line) but not its
cancellation, so a client disconnect can't abort its own accounting.
Recorder errors are logged, never surfaced: the response is already gone.

**Rejected.** A background writer goroutine with batching. Cheaper per
row, but it needs a flush-on-shutdown path, loses rows on a crash, and
would be the process's first long-lived goroutine. The client-visible cost
of the sync write is zero; revisit only if Phase 7 shows the DB write
limiting concurrency.

**Consequences.** Rows are written once, at the end; no "started" row.
Requests rejected before upstream (400/404) leave no row.

## 10. Stream token accounting: provider numbers, else a flagged estimate (Phase 3)

**Context.** Anthropic reports input tokens in `message_start` and output
tokens in `message_delta`. A stream cut before `message_delta` has no
output count.

**Decision.** `provider.Stream.Usage()` returns counts plus `*Reported`
flags. Completed streams store both provider numbers with
`usage_source = 'provider'`. If completion tokens weren't reported, the
gateway stores `ceil(bytes_delivered / 4)` with `usage_source =
'estimated'`; the same flag applies if the prompt count is missing.
Non-stream upstream errors store zeros, flagged estimated.

**Rejected.** A tokenizer dependency for accurate estimates. It's another
dep, it's model-specific, and the flag is what matters: billing code can
treat estimated rows differently. Revisit if estimated rows are ever a
meaningful share.

**Consequences.** `usage_events.usage_source` is the honesty bit for
everything downstream (rate limiting reconciliation in Phase 4, reports).

## 11. API keys: SHA-256 hashed, one indexed lookup per request (Phase 3)

**Context.** Keys must never be stored or logged in plaintext; revocation
should take effect immediately.

**Decision.** Keys are `llmgw_` + 32 random bytes (base64url). Stored:
`key_hash` (SHA-256 hex, unique index), `key_prefix` (12 chars, for
humans), `revoked_at`. Auth is one `SELECT ... WHERE key_hash = $1 AND
revoked_at IS NULL` per request. Unknown and revoked keys get the same
401; a lookup failure is a 500 (`auth_unavailable`), because telling the
client its key is invalid when the DB is down would be a lie. SHA-256
without salt is fine here: keys are 256 bits of entropy, not passwords.

**Rejected.** An in-process key cache. It saves ~one indexed query per
request at the cost of revocation lag. Phase 7 measures the query cost;
a TTL cache is the obvious lever if it shows up.

**Consequences.** `llmgw keys create --name X` is the only way to mint a
key; the plaintext is printed once to stdout.

## 12. Postgres image is pgvector/pgvector:pg16 from Phase 3; volumes are not portable across image families

**Context.** Phase 3 briefly shipped `postgres:16-alpine` because Docker
Hub was unreachable, with a note that "volumes carry over" to the pgvector
image later. That was wrong.

**Decision.** Use `pgvector/pgvector:pg16` (Debian, glibc) from Phase 3
onward. Switching an existing data volume between the alpine (musl) and
Debian (glibc) images is unsafe: the two libcs implement collations
differently, so text indexes built under one can be out of order under the
other, which Postgres reports as corruption (or worse, doesn't). The
change from alpine therefore requires a fresh volume:

    docker compose down -v      # destroys pgdata; there is no in-place path

**Rejected.** Keeping alpine and switching in Phase 6. Same problem, later,
with real data in the volume.

**Consequences.** Any future image change touching libc or major version
needs a dump/restore, never a volume reuse. The compose file says so.

## 13. Integration tests are a build tag, not a skip

**Context.** Store tests need Postgres. `t.Skip` when the URL was unset
made `go test ./...` look green while exercising nothing.

**Decision.** Files that need a database carry `//go:build integration`
and `t.Fatal` when `LLMGW_TEST_DATABASE_URL` is unset. `go test ./...` is
the hermetic unit suite; `scripts/integration.sh` starts the compose
postgres (host port 5433, to avoid colliding with a local postgres on
5432) and runs `-tags=integration ./...`. `make verify` runs unit,
integration and smoke.

**Rejected.** `t.Skip` with a message. A skip is silent in aggregate
output and rots unnoticed.

**Consequences.** `go vet` must be run with and without the tag or tagged
files aren't checked.

## 14. Rate limiting is per-key token buckets with lazy refill, in one process (Phase 4)

**Context.** Every key needs a requests-per-minute and tokens-per-minute
ceiling. Limits live in `api_keys.rpm_limit / tpm_limit` (NULL → config
`defaults.rpm / tpm`) and ride on `store.Key`, so a change is seen by the
very next request: there is no auth cache (#11). If one is ever added,
limit propagation lag becomes its TTL, automatically.

**Decision.** `internal/ratelimit`: one `bucket` per key holding two
gauges (requests, tokens) under **one `sync.Mutex`**. A gauge stores only
`level` and `last`; every access computes the refill from elapsed time in
integer milliseconds and advances `last` by the time it actually consumed,
so sub-token fractions carry over. Capacity equals the per-minute limit
(burst = one minute). No goroutine or ticker per key: a refill goroutine
per key would be K sleepers waking every second to do what a subtraction
does on demand. `Reserve` refills both gauges, checks both, and consumes
both or neither, so a TPM rejection never costs a request slot and vice
versa. The bucket lock is held for arithmetic only, never across I/O; the
`Reservation` carries a pointer, not the lock.

Limiter state is in-memory and **per process**. With N replicas each
enforces the full limit independently, so a key can get up to N× its
quota. The options when that matters: (a) Redis GCRA, one `EVAL` per
request that checks both dimensions atomically (~0.2 ms, one more
dependency and failure mode); (b) per-replica shares (limit/N, no
coordination, under-admits when traffic is skewed to one replica). (a) is
the right answer for a real multi-tenant deployment; not built now.

**Rejected.** Sliding-window log (exact, but O(requests) memory per key
and no natural token dimension). GCRA in-process (equivalent math, less
readable than "level and last refill" for a two-dimension bucket).

**Consequences.** Config caps limits at 50M/min so `elapsed_ms × cap`
can't overflow int64. `x-ratelimit-reset-*` is the time until the gauge
is full, formatted as a Go duration like OpenAI's own headers.

## 15. Bucket index is a plain mutex + map; benchmarks decide when to shard (Phase 4)

**Context.** The per-key buckets need an index. The access pattern is:
one lookup per request, keys written once and read many times, occasional
eviction.

**Decision.** `sync.Mutex` + `map[int64]*bucket`, lock held only for the
pointer lookup or insert. `bench_test.go` (`BenchmarkReserveSameKey`,
`BenchmarkReserveManyKeys`, `b.RunParallel`) is committed so the choice
is measurable; on the dev machine (Core 5 210H, Go 1.26) at 8 threads it
is 460 ns/op on one hot key vs 237 ns/op across 1024 keys, 1 alloc/op
(the `Reservation`). The gap is the per-bucket mutex, which is the
intended serialization point; the sub-linear scaling from 4 → 8 threads
on many keys (131 → 237 ns) is the map mutex.

**Rejected.** `sync.RWMutex`: for a critical section this short the
reader-count atomics cost more than the exclusion they avoid. `sync.Map`:
its lock-free `Load` is the best fit for "write once, read forever" keys,
and it is the first thing to try if the map mutex ever shows up in Phase 7
numbers, but eviction via `Range`+`Delete` and the interface boxing per
op make it a worse default. Sharded mutexes: the same upgrade with more
code; not until measured.

**Consequences.** The `bucket` pointer can be held by a request after the
janitor has deleted it from the map. The bucket carries an `evicted`
flag set under its own lock; `Reserve` re-looks-up on seeing it, and
`Reconcile` becomes a no-op rather than re-inserting (a re-inserted
bucket would start full: a free minute).

## 16. TPM is reserve-then-reconcile; overrun becomes debt, not a late rejection (Phase 4)

**Context.** Output tokens are unknown until the response ends. A limiter
that only charges afterwards can't stop a burst; one that charges
`max_tokens` upfront and never refunds punishes everyone who sets a
generous ceiling.

**Decision.** `Reserve` charges `ceil(prompt_chars / 4) + max_tokens`
(after the model default). `record()` reconciles exactly once per
request against the usage row's `prompt + completion`, provider-reported
or estimated (#10), on every exit path: JSON success, upstream error
(zeros → full refund), stream completed, stream error, and
client-cancelled stream. Refund is `reserved − actual`, capped at
capacity. If `actual > reserved` the gauge goes **negative**, floored at
`−capacity`, and later requests wait it out. Debt beats rejecting after
the fact because the tokens are already spent: a 429 after a 200 tells
the client nothing it can act on, while debt delays the *next* request by
exactly the overrun. A reservation larger than the key's TPM capacity is a
400 (`tokens_exceed_rate_limit`, `param: max_tokens`) with no usage row:
it could never succeed, so `Retry-After` would be a lie.

The janitor never evicts a bucket with an open reservation
(`inflight > 0`), so a reconcile always finds its bucket alive; idle TTL
(10 min) exceeds the longest refill-from-debt (2 min), so a re-created
bucket starting full is exactly what refill would have computed.

**Rejected.** Charging only the prompt upfront and the completion after:
lets a burst of `max_tokens` requests through. Streaming
`Reconcile` per chunk: more lock traffic for no better answer than one
settle at the end.

**Consequences.** `x-ratelimit-remaining-tokens` on a response reflects
the reservation, not the final count; the next response shows the
refund. Rate-limited requests leave a `usage_events` row with
`status = 'rate_limited'`, zero tokens, `usage_source = 'estimated'`.

## 17. The limiter is a handler step, not middleware; the janitor is owned by main (Phase 4)

**Context.** The order is auth → rate limit → upstream. TPM needs the
decoded body (prompt size, effective `max_tokens`).

**Decision.** `gateway.reserve` runs after route resolution and
`max_tokens` defaulting, before any provider call. `x-ratelimit-*`
headers are set before dispatch so they precede the SSE commit point
(#7). `Limiter.Run(ctx)` is the process's second long-lived goroutine
(after `Serve`); `main.serve` starts it, cancels it after `server.Run`
returns, and `Wait`s, so drain-time reservations still find a live
janitor and the process never exits mid-sweep. Tests cover it with
`testutil.NoLeaks`.

**Rejected.** RPM in middleware, TPM in the handler: breaks the
both-or-neither guarantee unless the middleware's charge is compensated
on a TPM rejection.

**Consequences.** Integration tests share one database and the store
tests reset its schema, so `scripts/integration.sh` runs with `-p 1`.

## 18. OpenAI-compatible adapter is a rename, not a translation; the served name is the gateway's call (Phase 5a)

**Context.** Failover needs a second upstream. The gateway's canonical
types are already the OpenAI wire shape (#1), so an adapter for any
OpenAI-compatible endpoint (OpenAI, vLLM, the mock) has no translation to
do. What it does need is the same validation, error classification, and
stream contract as the Anthropic adapter, so the gateway sees one kind of
failure regardless of which upstream produced it.

**Decision.** `internal/provider/openaicompat` marshals a copy of the
request with `model` swapped for the upstream name, validates under the
same rules as Anthropic (unknown fields, `n != 1`, tool roles,
`stream_options` without `stream` are all rejected, never dropped), and
maps failures onto the shared typed/sentinel errors. Streams always send
`stream_options.include_usage: true` upstream and forward the usage chunk
only if the client asked, so stream token counts are provider-reported,
never estimated. Both adapters now share `provider.ClassifyTransportError`,
`provider.ParseRetryAfter` (`UpstreamError.RetryAfter`, for Phase 5b) and
`provider.IdleTimer`.

Adapters keep the Phase 1 contract "response `model` = `req.Model`". The
gateway decides what name a response carries by handing each attempt a
copy of the request with that name filled in (`attemptRequest`). Every
attempt marshals its own body from the struct, so nothing downstream ever
holds a consumed `io.Reader`; that is what makes per-attempt body rebuild
free in 5b.

**Rejected.** Widening `Provider.ChatCompletion` with a served-model
parameter: touches both adapters and every test for a value only the
gateway cares about. Echoing the upstream's own `model` string verbatim:
real providers return snapshot names (`gpt-4o-2024-08-06`) that leak
provider detail and break "the model field is what you asked for or what
we told you".

**Consequences.** The mock gains `POST /v1/chat/completions` driven by the
same `X-Mock-*` controls. Adding a third OpenAI-compatible upstream is a
config entry, not code.

## 19. Models are ordered target chains; a different model must be declared (Phase 5a)

**Context.** Failover across providers changes nothing the client can
see when both targets run the same model. Failover to a *different* model
changes the answer, and a client that asked for `claude-sonnet-5` should
not silently get `gpt-4o`.

**Decision.** `models[].targets` is an ordered list of `(provider,
upstream_model)`; `targets[0]` is the primary. A target whose
`upstream_model` differs from the primary's must set `cross_model: true`
or config validation fails; `cross_model` on the primary is also an
error. A response served by a cross-model target reports that
`upstream_model` in `model`; a same-model target is invisible. "Same
model" is the literal same upstream identifier: a provider that renames a
model is declared cross-model and the client sees the real name. Every
response, including errors, carries `x-llmgw-provider` and
`x-llmgw-attempts`; a request the gateway's own limiter rejected carries
neither, since no upstream was attempted.

In 5a only `targets[0]` is dispatched; the chain is validated and
resolved so config and routing already have their final shape before the
retry loop (5b) and breaker (5c) consume it.

**Rejected.** A model-level `allow_cross_model` flag: coarser, and it
can't express "fallback A is the same model elsewhere, fallback B is a
different model". Trusting the operator that differently named targets
are the same model: nothing would then stop a typo from serving the
wrong model under the requested name.

**Consequences.** The legacy flat `provider`/`upstream_model` keys on a
model are rejected (unknown fields). Cross-model serving is validated in
5a but first exercised on the wire in 5b.

## 20. Three error classes; a timed-out request may already be billed (Phase 5b)

**Context.** After a failed upstream attempt the gateway can retry the
same target, move to the next one, or give up. Getting this wrong either
hammers a broken provider or fails requests a second try would have
served.

**Decision.** `provider.Classify(err)` returns one of three classes,
matched with `errors.As` on the typed errors and `errors.Is` on the
sentinels (a raw `net.Error` is accepted as a fallback):

| Input | Class |
|---|---|
| connect failure / reset before any response (`ErrUpstreamUnavailable`), header or idle timeout (`ErrUpstreamTimeout`), 429, 500, 502, 503, 504, 529, retryable stream error before the first token | retry-same |
| 401, 403 (logged at ERROR: the gateway's credential), unlisted 5xx, `ErrUpstreamMalformed`, non-retryable stream error | failover-only |
| 400, 404, 413, 422, unlisted 4xx, unsupported parameter, `context.Canceled` | fatal |

The loop (`gateway.attempt`) tries each target up to `retry.max_attempts`
times with full-jitter backoff, moves on for failover-only errors, and
stops on fatal ones. Nothing is classified after the commit point.

**A request that timed out after being sent may have been processed and
billed upstream.** LLM calls have no side effects beyond cost, so
retrying is semantically safe but can double-bill. That is the accepted
tradeoff; the alternative (never retrying timeouts) turns every slow
upstream into a client-visible failure.

**Rejected.** A boolean `Retryable`: it can't express "don't retry here,
but do try elsewhere", which is exactly the 401 and malformed cases.
String-matching on error text: brittle and provider-specific.

**Consequences.** `x-llmgw-attempts` counts upstream calls, including
those that were billed and discarded. Unlisted statuses fall into the
conservative bucket for their class (4xx fatal, 5xx failover-only).

## 21. The streaming commit point is the first content-bearing chunk (Phase 5b)

**Context.** #7 committed to a stream when the upstream returned 2xx,
because nothing had to be held. Both providers send a role/`message_start`
event before any token, and overload errors routinely arrive after it, so
committing there would make the commonest pre-token failure impossible
to fail over.

**Decision.** `streamCompletion` opens the upstream inside the attempt
loop and pulls until it has a chunk with content, a finish reason, or
usage (`pullToFirstContent`). At most one preceding chunk is held; a
second non-content chunk commits regardless, so the hold is bounded at
one. Only then are `x-llmgw-*` headers set, `WriteHeader` called, and the
held chunks flushed. Any failure before that point closes the stream and
returns to the loop like a JSON-path error. After it, Phase 2 behavior
is unchanged: one upstream, error event, no `[DONE]`.

Once `WriteHeader` has run the status line is on the wire and cannot be
replaced, and a client parsing SSE has already started a stream that a
second upstream's chunks would corrupt (different ids, a second role
announcement). That is why the header write, not the upstream 2xx, has to
be the last moment a retry is legal, and why it is deferred to the point
where there is real content to justify it.

**Rejected.** Buffering the first N chunks or N milliseconds to widen the
window: that is buffering (#6), and it hides real TTFT. Keeping the 2xx
commit point: streaming failover would then cover only connect and
status errors, not the overload errors that are the actual reason to
have it.

**Consequences.** Client TTFT is unchanged (the role chunk carries no
content; headers now arrive with the first token instead of before it).
A stream that ends cleanly with no content at all is malformed
(failover-only), not a success.

## 22. Per-attempt detail is a JSONB column on the usage row (Phase 5b)

**Context.** Debugging a failed-over request needs to know what each
attempt hit; billing needs the serving target. One row per client
request (#9) must stay one row.

**Decision.** `usage_events.attempts INTEGER` and `attempt_log JSONB`,
an array of `{provider, upstream_model, outcome, status, latency_ms}`.
`outcome` is a classification token (`status_503`, `timeout`,
`unavailable`, `malformed`, `stream_error`, `cancelled`, `ok`), never
upstream message text. `provider`/`upstream_model` on the row are the
last attempt's, i.e. the target that served or the last one that failed.
Limiter-rejected rows have `attempts = 0` and a NULL log.

**Rejected.** A `usage_attempts` child table: one sync insert becomes N,
or a transaction, on the response's critical path (#9), to serve
cross-request attempt analytics that nothing needs yet. If a report ever
wants p95 latency per provider per attempt, a view over
`jsonb_array_elements(attempt_log)` gets there without a schema change.

**Consequences.** The TPM reservation and RPM take happen once per
client request, before the loop; reconciliation happens once, against
the final row. Rows written before migration 0003 read as one attempt.

## 23. Circuit breaker: consecutive failures, one half-open probe, per target (Phase 5c)

**Context.** Failover alone still routes every request through a dead
primary first. With `max_attempts: 2` and a 60 s header timeout, each
client request waits up to two minutes before the fallback is tried, and
the dead provider keeps receiving full traffic × attempts while it is
trying to recover. Failover without a breaker hammers exactly the
upstream that most needs to be left alone.

**Decision.** `internal/breaker`: one breaker per distinct `(provider,
upstream_model)`, shared across every chain that names it. Closed →
Open after `failure_threshold` consecutive failures; Open refuses calls
for `cooldown`; then HalfOpen admits **one** probe at a time (a mutex
and a `probing` flag; `TestSingleProbeUnderLoad` proves it under 100
goroutines with `-race`). Probe success closes, probe failure re-opens
with a fresh cooldown. The contract is "one report per admitted call":
`Success`, `Failure`, or `Cancel`. The gateway reports a fatal-class
error other than cancellation as a success, because the target answered
and its health is what the breaker tracks; cancellation reports
`Cancel`, which only releases a probe slot so a client that disconnects
mid-probe can't leave the target half-open forever. Transitions are
reported through a callback fired after the lock is released and logged
(WARN on → Open).

`gateway.attempt` skips a target whose breaker refuses (logged with
`probe_in`), re-asks before each retry on the same target, and, if it
made no upstream call at all, returns 503 `all_upstreams_unavailable`
with `Retry-After` set to the soonest probe. Skips are not attempts:
`x-llmgw-attempts` and `usage_events.attempts` keep counting upstream
calls.

**Rejected.** A rolling error-rate window: the better statistic at high
volume, but it needs a ring buffer and a minimum sample size to avoid
opening on the first two requests of a quiet minute; a consecutive
count is simpler, less surprising at this traffic, and the threshold is
configurable. One breaker per provider: overload is per model (529 is),
and the chain is per target anyway.

**Consequences.** Only pre-commit outcomes feed the breaker; a stream
that dies after its first token is outside the loop and not counted.
Breaker state is per process, like the rate limiter (#14).

## 24. Two cache tiers: exact hash first, embedding only on a miss (Phase 6a)

**Context.** A semantic cache answers "have we seen something like this"
with an embedding and a nearest-neighbour query. The embedding is a paid
network call that has to complete *before* the upstream call can start,
so a semantic-only design adds its latency and its failure modes to every
request, including the exact repeats (retries, polling clients, test
suites) that make up most of a cache's hits.

**Decision.** `internal/cache` looks up in two tiers. The exact tier is a
SHA-256 of the canonical request (#25) against a unique B-tree on
`(key_id, request_hash)`: one indexed probe, no embedding. Only on an
exact miss does the semantic tier (6b) embed and query HNSW; the vector
computed for that lookup is carried to the async write, so a miss embeds
exactly once. Scope is the API key: every query filters `key_id`, and an
entry written under key A is invisible to key B (`TestCacheIsolationAcrossKeys`).

The pipeline is auth → route → rate limit → cache → attempt loop. The
cache comes *after* the limiter because the limiter is what stands
between a client and a paid embedding call; a hit refunds the TPM
reservation in full via the existing `Reconcile(0)` path (no tokens were
generated) and keeps the RPM slot (the request still cost a key lookup, a
cache query and, in 6b, an embedding). The price is that a key at its
TPM limit gets a 429 for a request that would have hit; the alternative
is unmetered embedding spend, which is worse.

The cache never fails a request: `Lookup` swallows store errors and
timeouts (`cache.lookup_timeout`, 200 ms) into a bypass with a reason,
a log line and a counter, and the request goes upstream.

**Rejected.** One tier where an exact repeat is "similarity = 1.0": one
query and one code path, but the embedding provider becomes a hard
dependency on every request. An in-process LRU for the exact tier:
faster, but per-replica and lost on restart; the project keeps one store.
Cache before the limiter: lets cache hits through under TPM pressure but
also lets a key drive unmetered embedding calls.

**Consequences.** `x-llmgw-cache: exact-hit | semantic-hit | miss |
bypass` is on every `/v1/chat/completions` response (`bypass` on
requests rejected before the cache step); hits carry
`x-llmgw-provider: cache` and `x-llmgw-attempts: 0`. A `stream: true`
hit is synthesized as OpenAI SSE (role chunk, content chunks split at
whitespace near 64 bytes, finish chunk, usage chunk if requested,
`[DONE]`) with one fresh id; a JSON hit gets a fresh `id` and `created`.
Streams are reassembled from delivered chunks for the write, but only
when the lookup was a miss, so an ineligible stream is never buffered.

## 25. Canonical request form and what must match exactly (Phase 6a)

**Context.** Two requests that mean the same thing must hash the same;
two that would be answered differently must not. JSON gives neither for
free: key order, whitespace, `1.0` vs `1`, `"stop": "x"` vs `["x"]`.

**Decision.** The hash input is a Go struct, not the client's bytes.
`cache.params` lists the fields that must match exactly — `model`,
`max_tokens`, `max_completion_tokens`, `temperature`, `top_p`, `stop` —
in fixed declaration order, and `cache.message` is `{role, content,
name}`. `encoding/json` is deterministic here: struct fields serialize
in declaration order, there are no maps (whose keys it would sort
anyway), floats use the shortest round-trippable form, and the values
come from `DecodeChatRequest`, so the client's formatting is gone before
hashing. HTML escaping is switched off so `<` embeds as `<`. Absent and
`null` both serialize as `null`; `"stop": []` is normalized to absent;
`name: ""` is omitted like the wire type does. What is *not*
normalized, on purpose: whitespace inside message content (a different
prompt is a different prompt; the semantic tier is for near-misses) and
absent `temperature` vs `0` (absent means "provider default", which the
provider may change).

`params_hash` covers the fields above; `request_hash` covers them plus
the full message list, system prompt included. The embedding input (6b)
is the same canonical message list: embedding only the last user turn
would make "and what about Paris?" hit across unrelated conversations.
Not hashed: `stream`/`stream_options` (a hit serves either), `n` (always
1 by then), `user` (an end-user label, not a sampling parameter; scope is
the API key). `TestParamsHashCoverage` reflects over `ChatRequest` and
fails when a field is on neither list, so adding `tools` or
`response_format` later forces the decision.

`tools`, `tool_choice` and `response_format` are still rejected at
decode (#2), so no `allow_tool_calls` route option exists: it would be
dead config.

Eligibility is two explicit tables (`cache.Eligible`, `cache.Writable`).
Lookup-side: route `cache.enabled`, `x-llmgw-cache: bypass`,
`temperature > 0` unless `allow_nonzero_temperature`, canonical input
longer than `cache.embedding.max_input_chars` (bypass, never truncate).
Write-side: not served by a `cross_model` target (a hit would keep
serving the fallback's answer under the requested name after the
primary recovers), `finish_reason == "stop"`, status completed (no
cancelled or errored streams), provider-reported usage on both counts,
non-empty content. `max_tokens` is matched exactly as specified; a
`finish_reason: stop` answer with 200 completion tokens would in fact be
valid for any `max_tokens ≥ 200`, and relaxing that is a one-line
predicate change if fragmentation ever matters.

**Rejected.** Hashing the raw body: breaks on formatting. A
`json.Marshal` of the whole `ChatRequest`: hashes `stream` and `user`
and silently starts hashing any field added later.

**Consequences.** Every eligibility row is a table-driven test case, and
the bypass reason is an expvar key (`bypass.<reason>`).

## 26. Writes are queued to one worker; the janitor is owned by main; costs are integer nano-USD (Phase 6a)

**Context.** A cache write on the response path would add a round trip
to every miss, and a goroutine per response has no owner. Expired rows
need deleting. `saved_cost` needs a price, and the project had none.

**Decision.** `Cache.Run(ctx)` owns two goroutines and returns only when
both exit: a **write worker** draining a bounded channel
(`cache.write_queue`, 1024) of upserts and hit-count increments, and an
**expiry janitor** on a ticker (`cache.janitor_interval`, 1 m) that
deletes `expires_at <= now` in batches of 1000 with `FOR UPDATE SKIP
LOCKED` until a batch comes back short. Enqueue is a non-blocking send
(`select` with `default`): a full queue drops the write, logs and counts
it (`write_drops`), and never backs up into request handling. On
cancellation the worker drains what was already accepted under one 5 s
deadline. When ctx is already done, `select` picks between the ready
cases at random, so a job taken on the queue branch is handed to the
drain rather than run on a dead context. `main` starts `Run` beside
`limiter.Run`, cancels both after `server.Run` returns and waits, so a
response completed during drain still gets its write. `now` is injected
everywhere: `expires_at > $now` in lookups, `$now` in sweeps.

Pricing lives on **targets** (`targets[].pricing`, USD per million
tokens), because that is what a provider charges; it is converted once
at load to integer nano-USD per token (`usage.Price`), so every cost is
an integer multiply and sums are exact. `usage_events` gains
`cost_nanousd` (the serving target's price), `saved_cost_nanousd` (on a
hit, the primary's price applied to the cached usage), `cache_result`,
`cache_similarity`, and `embedding_tokens` / `embedding_cost_nanousd`
for 6b. A hit row has `status = cache_hit`, `provider = cache`, zero
tokens, `attempts = 0`. Counters are `expvar` (`llmgw_cache` at
`/debug/vars`, on the public listener at the time; #40 moved it to the
admin listener): `exact_hits`, `semantic_hits`, `misses`,
`bypass.<reason>`, `embedding_errors`, `write_drops`, `write_errors`.

**Rejected.** A goroutine per write: no owner, no bound, no drain.
Synchronous write after `record()`: one more round trip on every miss for
a row nobody reads until the next request. `NUMERIC` for money: exact
too, but every read scans through `pgtype.Numeric`; float: rounding in
sums. Prices per model rather than per target: a cross-model fallback
has a different price.

**Consequences.** A pricing-free target records cost 0. Hit counting is
queued like any write, so `hit_count` lags by the queue. The leak check
covers `Run` in every test that starts it.

## 27. Schema: HNSW over cosine, dimension fixed in SQL, checked at startup (Phase 6a)

**Context.** The semantic tier (6b) needs a vector column and an ANN
index. The migration is static SQL, so the dimension cannot come from
config.

**Decision.** `0004_cache.sql` creates the extension and the whole
`cache_entries` table up front, including `embedding vector(1536)`
(`text-embedding-3-small`'s native width) and an HNSW index with
`vector_cosine_ops`, so 6b adds no migration. `cache.embedding.dims` is
validated at startup against `pg_attribute.atttypmod`; a mismatch is a
startup error that says the change is a migration (an `ALTER COLUMN
TYPE` on a populated column would rebuild the index over vectors from
another model, so that migration must also truncate). `CHECK ((embedding
IS NULL) = (embedding_model IS NULL))` means a vector never exists
without the name of the model that made it; 6a rows have both NULL.

HNSW rather than IVFFlat: IVFFlat partitions vectors into lists at build
time and needs representative data to build (an index on an empty table
is a bad one), and its recall drifts as the data drifts from the build
distribution, which a TTL-churned cache does constantly. HNSW is an
incrementally built graph: no training step, stable recall as rows come
and go, logarithmic query time. Costs: slower inserts (off the hot path
here) and roughly 3× the memory for the graph links. `m = 16,
ef_construction = 64` are pgvector's defaults, written down so tuning in
6b is a diff.

**Rejected.** Creating the vector column in 6b: a second migration for
one column. Dimension from config: migrations are plain SQL by project
rule, and a per-deployment schema would be untestable.

**Consequences.** Filtered ANN (a key's row buried under other keys'
vectors in the top candidates) is 6b's problem and is planned as
`hnsw.iterative_scan` with a bounded `max_scan_tuples`, with a recall
test that includes a control run proving the test can fail.

**Out of scope, for the "at scale" section.** Coalescing identical
concurrent misses (singleflight lives in `golang.org/x/sync`, a
dependency; two concurrent misses currently both go upstream and the
last write wins). Staleness when a provider silently updates a model
under the same name: the TTL is the only bound, and there is no signal
to invalidate on.

## 28. Semantic tier: embed once per miss, iterative HNSW scan under the key filter (Phase 6b)

**Context.** On an exact miss the cache asks whether a near-duplicate
exists. That needs an embedding (a paid call on the request path) and a
nearest-neighbour query that respects the key/model/params scope. The
scope is the hard part: pgvector's HNSW scan collects `ef_search`
nearest vectors first and applies `WHERE` afterwards, so a key whose one
relevant row sits behind hundreds of other keys' closer vectors gets an
empty result — a false miss that grows with tenant count.

**Decision.** `cache.Lookup` embeds the canonical message list (#25)
through `provider.Embedder` under its own deadline
(`cache.embedding.timeout`, 2 s), rejects a vector of the wrong
dimension, and runs `store.GetSemantic`: a read-only transaction that
sets `hnsw.iterative_scan = relaxed_order`, `hnsw.ef_search` and
`hnsw.max_scan_tuples` via `set_config(..., true)` (transaction-local,
parameterizable, no string-built `SET`), then `ORDER BY embedding <=> $1
... WHERE key_id, model, params_hash, embedding_model, expires_at LIMIT
1`. The threshold is applied in Go against `1 − distance`. Iterative
scan keeps walking the graph until a row passes the filter or
`max_scan_tuples` have been examined; the bound is the latency ceiling,
and past it the result is a miss, never a wrong hit. `relaxed_order` is
enough because a marginally out-of-order candidate can only lower the
similarity that is then threshold-checked. The vector from the lookup
rides on `Result.Embedding` to the async write, so a miss embeds exactly
once (`TestCacheSemanticHit` counts the calls). Embedding tokens and
cost are on every usage row that embedded, hit or miss.

Any embedding failure, timeout or dimension mismatch is a bypass
(`embedding_error`, counted twice: as a bypass reason and in
`embedding_errors`) and the request goes upstream unwritten. Requests
that `provider.ValidateRequest` rejects (unsupported field, `n != 1`,
tool roles) are bypassed *before* embedding (`invalid_request`): a cached
answer would hide their 400, and their embedding would be billed to a
request that leaves no usage row. That validation was duplicated in both
adapters and is now shared.

`TestCacheSemanticRecallUnderFilter` builds the bad case (400 rows of
key A nearer to the query than key B's target, plus 400 unrelated rows of
key B so the planner picks HNSW at all) and includes a control run with
iterative scan off that must miss, with `EXPLAIN` asserting the HNSW
index was used; a test whose control cannot fail proves nothing. A
finding from writing it: for a key with few rows the planner never
touches HNSW — it walks the `(key_id, request_hash)` B-tree and sorts
exactly — so the filtered-ANN problem only exists for keys with enough
rows to make the vector index the cheaper plan.

**Rejected.** Partial HNSW indexes per key: keys are created at runtime.
A large `LIMIT` post-filtered in Go: unbounded transfer and still wrong
when one tenant dominates the neighbourhood. `strict_order`: exact
ordering for a `LIMIT 1` we threshold anyway, at a materialization cost.

**Consequences.** `x-llmgw-cache-similarity` (4 decimals) on semantic
hits; `usage_events.cache_similarity` set. `pgvector-go` (plus its `pgx`
submodule) is the codec: `[]float32` goes over the wire as binary, 4
bytes per element, instead of a 15 KB text literal per lookup. pgx type
maps are per connection, so registration is an `AfterConnect` hook;
because the same pool runs migrations, the hook tolerates a database
where the `vector` type does not exist yet, and `Migrate` resets the pool
after applying anything so later connections register. Proven by the
fresh-volume smoke run.

## 29. The mock's embeddings have controllable geometry (Phase 6b)

**Context.** Hash-seeded random vectors are nearly orthogonal to each
other in 1536 dimensions, so they can express "different" but never
"near duplicate", and a threshold test needs both sides of the line.

**Decision.** `POST /v1/embeddings` on the mock reads tags out of the
input text: `@group=NAME` selects a hash-seeded unit centroid, and
`@dist=D` places the vector at cosine similarity exactly `1 − D` from it
(`v = (1−D)·c + √(1−(1−D)²)·p`, `p` a hash-seeded direction made
orthogonal to `c`). Inputs without a tag get their own hash-seeded unit
vector. The geometry is exported (`mockprovider.Embed`, `Cosine`) so
store tests seed rows with the same vectors the endpoint would produce.
`dimensions` is honored; `X-Mock-Status` / `X-Mock-Latency` and scripts
keyed by the embedding model name drive the error and timeout tests.

**Rejected.** A lookup table of canned vectors per phrase: every new
test case needs a new vector, and the similarity between two entries is
whatever the table says rather than something the test can state.

**Consequences.** Threshold-boundary tests are exact (`0.04` → hit at
0.95, `0.06` → miss). Two members of one group at `d1`, `d2` sit at
`≈ (1−d1)(1−d2)` from each other, which the recall test relies on.

## 30. The default threshold is provisional; the evaluation is a script, not a test (Phase 6b)

**Context.** Mock-embedding tests prove the mechanics — hashing,
scoping, expiry, thresholding, recall under filter — and nothing about
where the threshold should sit for real language. That depends on the
embedding model and the prompts, and measuring it costs money.

**Decision.** `scripts/eval-threshold` embeds a labeled set of
paraphrase pairs and near-miss pairs (`"2+2"` vs `"2+3"`,
`"Fahrenheit to Celsius"` vs `"Celsius to Fahrenheit"`, `"increase the
timeout"` vs `"decrease the timeout"`) exactly the way the gateway does
and reports precision/recall/F1 per threshold from 0.80 to 0.99. It
requires `OPENAI_API_KEY`, is run by hand, and is never part of `docker
compose up` or `make verify`; only its scoring function has a unit test.
The rule for reading it: a cache must never serve a wrong answer, so
pick the lowest threshold with zero false hits and then look at recall.

**The shipped default, `threshold: 0.95`, has not been measured.** No
embedding key was available when this phase was built. It is a
conservative starting point (published cosine similarities for
`text-embedding-3-small` paraphrases typically sit in the low-to-mid
0.9s, and near-miss pairs that differ by one number can also land
there, which is why a measurement is needed rather than a guess).
Until a run of the script is pasted here, config.yaml and this entry
both say provisional. When it is run: record the model, dimensions,
date, and the table, and set the default to what the rule above gives.

**Rejected.** Shipping without the script and calling 0.95 "the"
threshold. Making the evaluation an integration test: it would need a
key in CI and would turn a judgment call into a pass/fail line.

**Consequences.** `allow_nonzero_temperature` and the threshold are
per-route, so a route that tolerates near-miss risk can set 0.90 while a
route that must not can set 0.98, without a global decision.

**Out of scope (unchanged from #27).** Singleflight coalescing of
concurrent identical misses; staleness under silent model updates.

## 31. The load generator is our own stdlib binary, and it is open-loop (Phase 7a)

**Context.** Phase 7 has to produce added latency, streaming TTFT and
inter-chunk timings, cache-tier costs, failover cost, a saturation point
and a hit rate that can be checked against the workload that produced it.

**Decision.** `cmd/loadgen`, stdlib only. Load is **open loop**: the
arrival schedule is fixed up front (`send[i] = t0 + i/rate`), every slot
is issued regardless of how many requests are already in flight, and
latency is measured from the **intended** send time. A closed-loop
generator only sends after the previous response returns, so during a
stall it issues nothing and the requests a real client population would
have sent — the slow ones — never enter the sample. That is coordinated
omission, and it makes the measured tail better than the real one.
Closed loop is used only for the throughput sweep, where the question is
"how many can it finish"; those rows are labelled as service times.

Supporting choices: all samples are kept and sorted, so percentiles are
exact (nearest rank, never interpolated, so every number printed is a
value that occurred); the warmup is excluded by wall-clock window, not by
request count; each scenario runs three times and reports the median of
each percentile with the min–max spread; the scheduler sleeps to just
before each slot and then spins for the last 250µs, because a plain timer
overshoots by a few hundred microseconds on this machine and that
overshoot lands in every sample; and a run whose scheduling lag p99
exceeds 2ms, or which hit the in-flight cap, is marked **invalid** in its
results file rather than quietly reported. The lag itself is published
per scenario, so a reader can see how much of any figure was the
generator.

**Rejected.** vegeta (a dependency that would still need custom code to
parse SSE for TTFT, to drive a Zipf/near-duplicate cache workload, and to
join the gateway's own timings to the client sample) and k6 (a JavaScript
runtime: an environment dependency in the one phase whose point is that
the numbers reproduce from what is committed). Also rejected: blocking
the scheduler when the in-flight cap is reached, which would slow the
schedule and reintroduce coordinated omission through the back door.

**Consequences.** `results/*.json` is the only source for README numbers;
`loadgen render` generates the tables and nothing is typed by hand. The
committed `openloop_test.go` contains the regression test for the whole
argument: the same stalling handler measured both ways, where the
closed-loop p99 looks healthy and the open-loop p99 does not.

## 32. Added latency is measured twice: externally and, as the headline, internally (Phase 7a)

**Context.** "Gateway p99 minus direct-to-mock p99" is the obvious
measurement and is the one usually published. It is also a difference of
percentiles computed over two different sets of requests, which is not the
percentile of per-request differences; the two can disagree, and at p99 they
usually do.

**Decision.** Keep the external comparison (same mock settings, same
request, same pinning, both arms through the published port so the NAT hop
cancels) and label it as a difference of percentiles. Add a paired internal
measurement: the gateway records, per request, `overhead = handler wall time
− time blocked upstream − retry backoff`, at microsecond resolution, and
emits it as one log line (`msg:"bench"`) when `LLMGW_BENCH_METRICS=1`.
`loadgen analyze` merges those lines into the result file, filtered to each
repetition's measurement window.

What counts as what: chat attempts (already timed by the attempt loop) and
the semantic tier's embedding call are **upstream**; Postgres — auth lookup,
cache lookup, and the synchronous usage write — is **gateway overhead**,
because it is our own infrastructure and the client waits for it (net/http
holds a buffered non-streaming body until the handler returns). The usage
write is reported separately inside overhead so its share is visible. Retry
backoff is **neither**: the gateway is deliberately asleep, and folding a
200ms sleep into "overhead" would make the retry policy look like a defect.
On the stream path the same subtraction is done around each `Stream.Next`,
so overhead there is the gateway's work plus the client writes.

**Rejected.** An expvar histogram with fixed buckets: cheaper to read, but
it fixes bucket boundaries before the scale is known, and estimating p99
from buckets in the phase that refuses to estimate anything else is
incoherent. A `//go:build bench` tag: the benchmarked binary would not be
the shipped binary. A response header carrying the overhead: it would have
to be written before the body, so it could not include the response write or
the usage write.

**Consequences.** Two extra `time.Since` calls and one log line per request,
behind one boolean that is off by default. pprof and expvar move to an
optional admin listener (`LLMGW_ADMIN_ADDR`, loopback in compose) registered
on an explicit mux; `net/http/pprof`'s import still writes to
`http.DefaultServeMux`, which this process never serves, and a test asserts
the public listener 404s on `/debug/pprof/`.

## 33. The bench stack pins CPUs, and the mock grew persistent per-model defaults (Phase 7a)

**Context.** The generator runs on the same machine as the thing it
measures, on a hybrid CPU (P-cores with SMT siblings, E-cores without).
Unpinned, a generator goroutine and a gateway goroutine contend for a core
and the "added latency" includes the generator's scheduling; pinned by CPU
number, a service can land on P-cores in one run and E-cores in the next,
an effect larger than anything being measured.

**Decision.** `docker-compose.bench.yml` pins `cpuset` per service and
`scripts/bench.sh` fills those from the machine's real topology, allocating
**whole physical cores** (all siblings together): two to the gateway, two to
the mock, one to Postgres, the rest to the generator via `taskset`. The
assignment and `GOMAXPROCS` are recorded in every results file, and the
script fails rather than guessing if the topology is smaller than that. The
usage writer and the cache janitor keep running: they are part of what a
real deployment pays.

The mock gained `POST /mock/defaults`: control headers that persist for
every call naming a model, overridden (not merged) by a pending script step.
Scripts are a finite consumed list, which suits a test asserting a sequence;
a benchmark needs "every call for this model takes 25ms" to hold for
minutes, and since the gateway correctly never forwards a client's headers
upstream, there was no other way for a load generator to set upstream
behaviour.

**Rejected.** Running the generator in a container on the compose network:
it would take its cores from the same pool and the two arms would no longer
share an identical network path. A separate "breaker open" load scenario:
the shipped `failure_threshold` would open the breaker seconds into the
failover scenario and silently turn it into a different measurement, so
`config.bench.yaml` disables the breaker (and says so) while the skip path
is measured by `BenchmarkAllow` instead.

**Consequences.** `config.bench.yaml` is a committed bench-only topology
with a test that keeps it parseable. benchstat is not used: its only
invocation that does not enter `go.mod` (`go run ...@latest`) needs the
network at benchmark time, so `bench.sh` computes the median of ten
iterations from the committed raw output instead. Mock latencies (25ms
chat, 25ms TTFT / 5ms per chunk, 20ms embeddings) are far faster than a real
provider on purpose, to make gateway overhead a measurable fraction; the
README has to restate the overhead against realistic provider latency.

## 34. What the benchmarks showed, and what stays as it is (Phase 7a-ii)

**Context.** #9 wrote the synchronous usage write "revisit only if Phase 7
shows the DB write limiting concurrency". Phase 7 now has numbers, from
`results/` (3 × 60s per scenario, gateway 2 physical cores, mock 2,
Postgres 1, generator pinned to the rest).

**What the numbers say.**

* Added latency on the non-streaming path is **1.4ms p50 / 1.6ms p99**
  externally, and the paired internal overhead is **973µs p50 / 1.7ms p99**,
  of which the synchronous usage write is **879µs p50** — the majority.
  Streaming adds **1.7ms p50 TTFT** and essentially nothing per chunk
  (46µs p50, 324µs p99).
* The gateway is not CPU-bound at these rates: the CPU profile under
  `gw-json` at 200 rps shows 13% utilisation, with raw socket syscalls the
  largest flat cost (21.8%), the upstream client 17% cumulative, the usage
  write 8.5%, request JSON decode 6.2%.
* Closed-loop sweep: the gateway reaches **4337 req/s at 128 workers** with
  no errors, against **4837 req/s** straight to the mock, so ~90% of the
  mock's own ceiling and the mock is demonstrably not the limit.
* The exact cache tier serves **400 rps at 1.2ms p50**. The semantic tier,
  with Postgres on one core, serves 100% of requests at 25/50/100 rps
  (24–31ms p50) and **collapses between 100 and 200 rps**: at 200 rps, 65%
  of lookups exceed `cache.lookup_timeout` and the cache bypasses, the
  write queue fills and drops, and p50 goes to 417ms.

**Decision.** Nothing changes in the gateway. The synchronous usage write
(#9) stays: it costs ~0.9ms on a request whose upstream will take hundreds
of milliseconds, and the alternative — a background batching writer — buys
that back at the price of a flush-on-shutdown path and lost rows on a crash.
The bench environment is not re-tuned to make the cache look better: a
one-core Postgres is the stated environment, and the honest result is that
the semantic tier's ceiling on this hardware is a database ceiling, not a
gateway one.

**The bypass behaviour is the design working.** #26 says the cache must
never fail a request. At 200 rps it stopped answering and let every request
through to the upstream, correct but useless. That is the right failure
mode and the wrong operating point, and the README says so: the number to
publish is the capacity, not a latency measured while the tier was giving up.

**Rejected.** Raising `cache.lookup_timeout` so the 200 rps run would
"pass": it would trade a fast bypass for a slow request and hide the
ceiling. Giving Postgres more cores for the cache scenarios only: the
scenarios would no longer be comparable with each other.

**Consequences.** `results/*.json` and `RESULTS.md` are committed; logs
(1.1GB) and the raw pprof are not. Per-repetition validity is recorded and
invalid repetitions are excluded from the medians and listed. Every cache
table carries a bypass column, because a latency measured while the cache
bypassed is not a measurement of that tier. `scripts/eval-threshold` gained
`-embeddings-url`, `-key-env` and `-delay` so the threshold evaluation can
run against any OpenAI-compatible embeddings endpoint, including free tiers
whose path is not `base_url + /v1/embeddings`; the shipped adapter's path
contract is unchanged.

## 35. The semantic lookup never reaches its HNSW index (Phase 7b)

> **Superseded in part by #41 (Phase 8).** The observation below is
> correct and reproduces exactly. The diagnosis is not: the index is not
> declined because of the filters or the query shape, but because the
> planner prices the index path as if it returns every matching row, so
> the *width of the row* decides the plan. #41 has the isolation and the
> fix. The "capacity is a few thousand rows" conclusion no longer holds;
> the remaining ceiling has a different cause, also recorded in #41.

**Context.** #28 built the semantic tier as one statement: filter by key,
model, params hash, embedding model and freshness, order by cosine distance,
limit 1, with `hnsw.iterative_scan` set so a key's entry buried under other
keys' vectors is still found. The risk noted there was filtered ANN
behaviour. Phase 7's benchmarks made it concrete: the tier serves 200 req/s
against a two-row table and is unusable at 50 req/s against four thousand
rows.

**What the plan says.** `EXPLAIN (ANALYZE)` against a 4,623-row table where
every row shares one `key_id`, so the filter matches everything:

| query | plan | time |
|---|---|---|
| order by distance, no filters | Seq Scan | 28.2 ms |
| same, `enable_seqscan = off` | **HNSW Index Scan** | **2.0 ms** |
| the real lookup, with filters | Seq Scan → Sort | 29.9 ms |
| same, `enable_seqscan = off` | `expires_at` btree → Sort | 29.9 ms |

Postgres costs a sequential scan below the HNSW index scan at this table
size and computes 4,623 cosine distances over 1536 dimensions per lookup. The
index is present and valid and answers the same question 14× faster. With the
real predicates it is not chosen even with sequential scans disabled: the
btree on `expires_at` plus a sort costs less than the vector index.

**Decision.** Record it, publish it, and do not fix it inside Phase 7. The
phase's remit is measurement and the README; a query redesign is its own
change with its own tests, and shipping it as an unplanned edit at the end of
a benchmarking phase is how a measured result becomes an unmeasured one. The
README states the defect with the plan output, the Zipf hit-rate scenario is
reported as **blocked** rather than published at 0%, and fixing the lookup is
the first item under "what I'd do differently at scale".

**Rejected.** Raising `cache.lookup_timeout` so the runs stop bypassing:
trades a fast bypass for a slow request and hides the problem. Dropping the
`expires_at` btree to make the vector index look cheaper: a guess at the
planner, untested, and it would not explain the no-filter case where a
sequential scan is still preferred. Quietly re-running the benchmarks at a
table size small enough to look good: that is the uncontrolled measurement
this phase exists to eliminate.

**Consequences.** `cache_entries` row count is now recorded with every
benchmark scenario and rendered beside every cache latency, because index size
is a variable of the measurement and not a constant. The semantic tier's
honest current claim is "correct, and fast while the index is small"; its
capacity is a few thousand entries until the lookup is reshaped. The exact
tier is unaffected — it is a btree lookup and serves 400 req/s at 1.3 ms.

## 36. The threshold evaluation, run: one model has no usable threshold (Phase 7b)

**Context.** #30 shipped `threshold: 0.95` marked provisional, with
`scripts/eval-threshold` committed and unrun because no embedding key was
available. A Gemini free-tier key made a run possible, against
`gemini-embedding-001` through Google's OpenAI-compatible endpoint (default
dimensions, no task type). The script gained `-embeddings-url`, `-key-env` and
`-delay` for that, since the endpoint's path is not `base_url + /v1/embeddings`.

**Result** (42 labelled pairs, 17 paraphrases that must hit, 25 near-misses
that must not; full output in `results/threshold-eval.txt`):

| threshold | precision | recall | false hits |
|---|---|---|---|
| 0.95 (shipped) | 0.810 | 1.000 | **4** |
| 0.97 | 0.895 | 1.000 | 2 |
| 0.98 | 0.923 | 0.706 | 1 |
| 0.99 | 1.000 | 0.176 | **0** |

**This model has no usable threshold.** The first zero-false-hit value is
0.99, where recall is 17.6%. The cause is that it compresses similarity near
1.0 and ranks meaning-changing edits above genuine paraphrases: "9am" vs
"9pm" scores 0.9870, "timeout to 30 seconds" vs "to 60 seconds" 0.9790, both
above the true pair "Translate 'good morning' into Spanish" / "How do you say
'good morning' in Spanish?" at 0.9735. A scalar cut-off cannot separate
those, so no tuning of `threshold` makes this model safe for a cache that
must not answer a question it was not asked.

**Decision.** Keep `config.yaml` at `threshold: 0.95` naming
`text-embedding-3-small`, and keep it marked unmeasured, because the run
characterises a different model. Do not switch the configured embedding model
to the measured one: it is the one model now known to be unsuitable. Record
the run in the README as evidence for a stronger claim than a number — that a
guessed threshold is not conservative but unknown, since 0.95 looked safe and
produced four wrong answers on a 42-pair set.

**Rejected.** Presenting the Gemini table as validation of the 0.95 default:
it is a different model and it *fails* at that threshold. Tuning the pairs
until a clean threshold appeared: that is fitting the test to the answer.
Retrying with Gemini's native API and a `task_type` to get a better curve:
worth doing, but it is a change to the embedding adapter and belongs in its
own phase, not appended to a documentation phase.

**Consequences.** The README states the semantic tier should be treated as
off until measured per model, with the false-hit column as the thing to read.
`-embeddings-url` and `-key-env` mean the next run can be against any
provider without touching the shipped adapter, whose path contract is
unchanged.

## 37. CI runs the committed scripts, and a skipped test fails the build (Phase 8)

**Context.** `make verify` has been the definition of "this phase is done"
since Phase 1: gofmt, vet, `go test -race`, the integration suite behind
`-tags=integration`, and the compose smoke test. It only ever ran on one
laptop. Phase 8 puts it on GitHub Actions, which raises a question the
Makefile never had to answer: CI has no `docker compose`-shaped Postgres
sitting on port 5433, it has a service container.

**Decision.** The workflow invokes the same scripts, and injects the
database instead of describing the suite again. `scripts/integration.sh`
starts compose only when `LLMGW_TEST_DATABASE_URL` is unset; CI sets it to
the `pgvector/pgvector:pg16` service container and the script runs the
identical `go test -p 1 -tags=integration ./...` a laptop runs. Five jobs:
`lint` (gofmt as a failure, `go vet`, golangci-lint), `unit`, `fuzz`,
`integration`, and `compose` (`docker compose up --build --wait` +
`smoke.sh`), so the compose path is verified on every push rather than
before a release. Go's version comes from `go.mod` via `setup-go`, and the
Dockerfile moved from `golang:1.26-alpine` to `1.25-alpine` so the image and
the tested toolchain are the same one.

Skips are turned into failures. `scripts/gotest.sh` runs `go test -json`,
reproduces the human-readable output through `jq`, and fails if any event
has `Action == "skip"` with a non-null `.Test` — the non-null check matters
because a package with no test files reports a skip of its own. #13 decided
that database tests `t.Fatal` rather than skip; this is the mechanism that
keeps that true, since nothing else distinguishes "ran and passed" from
"never ran" in a green summary. Verified by committing a `t.Skip`
temporarily and watching the runner exit 1.

golangci-lint (errcheck, govet, staticcheck, ineffassign) is installed as a
pinned binary by both CI and `make lint`, so it never enters `go.mod`.

**Rejected.** Inlining the test commands into the YAML: it reads better in
the workflow file, but it forks the definition of the suite — the next
phase that adds a flag to `integration.sh` leaves CI running the previous
command, and the badge starts certifying something nobody runs locally. For
a project whose rule is that every README claim is backed by a committed
run, that is the worse failure. Also rejected: the
`golangci-lint-action`, in favour of a `go install` at a pinned version —
one less third-party action, and one version string shared with the
Makefile. And `-race` during fuzzing: it costs roughly an order of
magnitude in executions per second, and the seed corpus already runs under
`-race` in the unit job.

**Consequences.** CI is about six minutes wall clock, with lint/unit/fuzz
failing inside three. A change to the integration or smoke procedure is
made once, in the script. The two Go version pins (`go.mod`, Dockerfile)
and the two golangci-lint pins (Makefile, workflow) must be kept in step by
hand; both pairs carry a comment saying so.

## 38. Fuzzing the two parsers, and the writer defect it found (Phase 8)

**Context.** Two places in the gateway consume bytes it did not produce:
`sse.Reader`, which parses whatever an upstream streams back, and
`openai.DecodeChatRequest`, which parses client request bodies. Both were
table-tested against the inputs we thought of.

**Decision.** Three stdlib fuzz targets, 30s each in CI, seeded from the
existing table cases:

- `FuzzReaderNext` — arbitrary bytes, optionally delivered in small chunks
  and under a small line limit. Properties: no panic, termination within
  one event per input byte, every error is `io.EOF` or `ErrLineTooLong`,
  and the total bytes returned never exceed the bytes given.
- `FuzzWriteRead` — anything `Writer.Send` accepts must parse back through
  `Reader` as exactly one event with identical data.
- `FuzzDecodeChatRequest` — no panic, and on success `Unsupported` is
  exactly the set of unknown non-null top-level keys, recomputed
  independently from a `map[string]json.RawMessage` decode against a
  duplicated field list, so the test cannot agree with the decoder by
  construction. The decoded request is then run through
  `provider.ValidateRequest`, which must not reject a parameter that is not
  in the request.

**The defect.** `FuzzWriteRead` failed on its second seed. `Writer.Send`
wrote `data: %s\n\n` with the payload interpolated raw, so a payload
containing a newline ended the event early: `Send("line1\nline2")` put
`data: line1\nline2\n\n` on the wire, which a conforming reader — including
ours — parses as the single event `line1`. The rest was silently dropped.
`Send` now emits one `data:` line per line of payload, as the SSE spec
requires, and rejects a payload containing a carriage return with
`ErrUnencodableData`, since `\r` is a line terminator on the wire and has no
escape. The whole event is still built in one buffer and written once.

This was not reachable in production: every payload the gateway sends is
either `json.Marshal` output, which escapes newlines, or `[DONE]`. It was a
latent trap for the next thing to write a non-JSON event, and the fix makes
the round trip unconditional, which is what the fuzz target now asserts.

**Rejected.** Documenting "data must not contain newlines" as a precondition
instead of handling it: the format has an encoding for this exact case, and
a contract that a caller can violate silently is worse than three lines of
encoding. Fuzzing the canonical cache-key builder as well: it consumes
already-decoded requests, not untrusted bytes, and `TestParamsHashCoverage`
already pins its field list.

**Consequences.** `make fuzz` runs the same 30s per target as CI. A crasher
found in CI is written to the package's `testdata/fuzz/` and uploaded as a
build artifact, since it otherwise dies with the runner; committed crashers
become permanent regression cases. `TestWriterMultiLineData` pins the new
encoding, including the two rejected carriage-return forms.

## 39. Panics answer in the OpenAI error shape, or abort a committed stream (Phase 8)

**Context.** `net/http` already recovers a panicking handler, so one bad
request has never taken the process down. What it does is invisible: the
client gets a closed connection with no body, and the stack goes to stderr
outside the JSON log, with no request_id to tie it to anything.

**Decision.** `middleware.Recover`, placed inside `AccessLog` and inside
`RequestID` — inside `AccessLog` so the access line records the 500 it
writes rather than a 200, inside `RequestID` so the stack carries the same
request_id the client was handed. Uncommitted responses get a 500 in the
standard envelope (`api_error` / `internal_error`), with the panic value
logged and never sent. A committed response — a stream past its first
content-bearing chunk, #21 — cannot be answered, so it re-panics with
`http.ErrAbortHandler`: the stdlib's own signal to drop the connection
without printing a second stack. An `ErrAbortHandler` arriving from below is
passed through untouched.

Commitment is tracked by a `ResponseWriter` wrapper that intercepts
`FlushError` as well as `Write` and `WriteHeader`, because
`http.ResponseController.Flush` reaches the real writer through `Unwrap`: a
handler that flushed without an explicit `WriteHeader` has still sent its
headers, and must not then be handed a JSON body. `AccessLog` now emits its
line from a `defer`, so a request that aborts still appears in the log —
an aborted request vanishing from the access log is precisely the case an
operator needs to see.

**Rejected.** Writing the 500 regardless of commitment: it appends a JSON
object to a half-written SSE stream, which is worse than a truncated one —
the client parses it as a chunk. Recovering per goroutine inside the cache
writer and the janitor: `recover` does not cross goroutines, those are
long-lived and owned by `Cache.Run`, and a panic there is a bug that should
stop the process rather than leave a queue quietly unserviced.

**Consequences.** A panic now costs one request and one log line. The test
that matters is `TestPanicDoesNotDisturbConcurrentStream`: a slow stream
runs while eight panicking requests hit the same server, and every chunk
still arrives, in order, with each panicking request getting its own
well-formed 500. The added wrapper is checked not to hide
`SetWriteDeadline`, which `sse.Writer` needs for its rolling per-write
deadline (#8).

## 40. expvar moves to the admin listener (Phase 8)

**Context.** #26 put the cache counters on `expvar` and mounted
`expvar.Handler()` on the public mux next to `/healthz`, with a code
comment conceding that a real deployment would bind it elsewhere. #31 then
built exactly that listener for pprof — `LLMGW_ADMIN_ADDR`, loopback-bound
in compose — on the reasoning that a profile describes the process and the
shape of every tenant's traffic through it, so it is not something an API
client may ask for. That reasoning applies unchanged to expvar, which was
left where it was.

**Decision.** The public mux serves `/healthz` and `/v1/`, nothing else.
`expvar` is served only by the admin listener, which already had it
registered. The default `docker-compose.yml` now sets
`LLMGW_ADMIN_ADDR: ":6060"` and publishes it as `127.0.0.1:6060`, matching
the bench compose, so the counters remain reachable for operators and for
`smoke.sh` without being reachable from outside the host.

What was actually exposed: Go's `expvar` publishes `cmdline` and `memstats`
by default, alongside `llmgw_cache`. So an unauthenticated client of the
gateway could read the process command line, heap and GC statistics, and
per-deployment cache hit rates. None of it is a credential, and the cache
counters are not per-tenant, but none of it is the client's business
either, and it is the kind of thing that is free to close now and awkward
to close after someone builds a dashboard against it.

**Rejected.** Authenticating `/debug/vars` with an API key: it makes a
tenant credential into an operator credential, which is the wrong direction
— the fix is a different listener, not a different check on the same one.
Leaving it and documenting it: the README already documented it as a
limitation, and a documented hole is still a hole when closing it costs
three lines.

**Consequences.** `smoke.sh` reads the counters from `127.0.0.1:6060` and
additionally asserts the public listener answers 404 for `/debug/vars`, so
a future re-mount fails the build. `TestAuthRequired` pins the same for
`/debug/vars` and `/debug/pprof/`, with and without a valid key. Anyone
running the gateway outside compose without `LLMGW_ADMIN_ADDR` set now has
no expvar endpoint at all; that is the intended default, and the README
says so.

## 41. The vector table must be narrow; row width decides the plan (Phase 8)

**Context.** #35 recorded that the semantic lookup degrades to a ~28 ms
sequential scan at roughly four thousand rows, and concluded that the
query shape never reaches the HNSW index — that filtered ANN was the
risk #28 predicted, arriving. The README published that as the tier's
ceiling and marked the Zipf hit-rate scenario blocked behind it. Phase 8
set out to fix the lookup and had to establish the cause first.

**What reproduces, and what does not.** The benchmark replicates within
1.5 % (`cache-miss` p50 330.3 ms committed vs 335.2 ms re-run), and the
big-index semantic runs replicate almost exactly (376.2 → 376.7 ms at
50/s; 668.0 → 704.2 ms at 200/s). The sequential scan is real: on the
live bench table the gateway's own query plans as a Seq Scan at 26.9 ms.

What does *not* hold up is the explanation. The index is chosen happily
under every condition #35 names — all rows under one `key_id`, clustered
near-duplicate geometry, stale statistics, iterative scan on or off —
provided one thing is true: the rows are narrow. Five candidate fixes
were measured and all failed: `REINDEX` (the index is not bloated; a
fresh build is byte-for-byte the same size), raising
`cosine_distance` to `COST 100`, `hnsw.iterative_scan = off`, rewriting
the query as a CTE or subquery with an inner `LIMIT`, and forcing the
payload out of line with `SET STORAGE EXTERNAL`.

**The mechanism.** `ORDER BY embedding <=> $1 LIMIT 1` applies the LIMIT
*above* the scan, and the limit never reaches the index path's cost
estimate: the planner prices that path as if it returns every row the
WHERE clause matches, and the price of that imagined work is heap
fetches. Wider rows therefore make the vector index look more expensive,
while the sequential scan's real cost — detoasting N vectors and
computing N 1536-dimension distances — is costed at almost nothing,
because Postgres charges neither detoasting nor the true expense of the
distance operator. Isolated on the benchmark's own table, identical
vectors and an identical index in both arms:

| table | heap | plan | time |
|---|---|---|---|
| `response`/`usage` in `cache_entries` | 572 pages | Seq Scan | 26.9 ms |
| payload moved to a side table | 125 pages | **HNSW Index Scan** | **1.5 ms** |

**Decision.** Migration 0005 moves `response` and `usage` into
`cache_payloads`, keyed by entry id with `ON DELETE CASCADE`. The
ordering scan touches only the narrow `cache_entries`; the winning row's
payload is then a single primary-key lookup costed at 8 units. The
lookup SQL is otherwise unchanged — this is a schema fix, not a query
fix. `PutEntry` writes both rows in one statement (a CTE whose
`RETURNING id` feeds the payload upsert), so one round trip stays one
round trip and the two tables cannot diverge. The migration forces a
table rewrite with a no-op type change, because `DROP COLUMN` only marks
the attribute dropped: the bytes stay in every existing tuple, the heap
stays wide, and the fix would otherwise do nothing on upgrade until some
later vacuum. `VACUUM FULL` would also work but cannot run inside the
migration's transaction.

**Rejected.** Keeping the payload and tuning the planner: all five knobs
above were measured and none moves the decision, because none of them
changes the estimated row count on the index path. Dropping the
`expires_at` btree so it stops winning when sequential scans are
disabled: it is the janitor's index, and removing it treats a symptom of
a cost estimate rather than its cause. Raising `cosine_distance`'s cost
permanently: it makes the sequential scan more honest (cost 675 → 1603)
but still loses to a heap-fetch estimate for 3,748 rows, and it edits an
extension's catalog entry for no measured benefit.

**Consequences.** End to end on the pinned bench stack, same scenario and
rates, ~3,700 entries both times: 376.7 → 198.8 ms p50 at 50/s, 704.2 →
379.2 ms at 200/s, with the lookup itself going 26.9 ms → 1.9 ms. The
write path costs about 2 % more (`cache-miss` 335.2 → 342.5 ms p50)
because each write now inserts two rows; that is the price of the fix and
it is paid on misses only.

**What this does not fix, stated plainly.** 122.8 ms of internal time
against a 1.9 ms lookup means the plan was not the only cost. At the same
200/s the tier serves 23.8 ms against a two-row table and 379.2 ms
against 3,694 rows, and the isolated lookup difference (1.3 ms vs 1.9 ms)
comes nowhere near explaining that. Something still scales with index
size under concurrency — the leading candidates are HNSW scan CPU on the
single physical core the bench stack pins Postgres to, and the number of
Postgres round trips per request (exact lookup, semantic lookup,
`hit_count` UPDATE, synchronous usage INSERT). #35 attributed all of this
to the sequential scan; only part of it was. The rest is open, and is
recorded as open rather than folded into this fix's result.

**Consequence for the tests.** The regression test written earlier in
Phase 8 (#37) stored a 200-byte payload, so it passed against the bug it
was written to catch. Row width being the entire variable, a plan test
whose rows are not production-width certifies nothing. It now pads to the
~1.2 kB the benchmark produces, EXPLAINs the statement `GetSemantic`
actually runs, asserts the HNSW index is chosen without forcing it, and
logs the heap page count so a future failure says why.

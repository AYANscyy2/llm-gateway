# llmgw

[![ci](https://github.com/AYANscyy2/llm-gateway/actions/workflows/ci.yml/badge.svg)](https://github.com/AYANscyy2/llm-gateway/actions/workflows/ci.yml)

An OpenAI-compatible LLM gateway in Go. One endpoint in front of several
providers, with the things a shared endpoint actually needs: per-key
authentication and rate limiting, retry and failover across providers, a
circuit breaker, a two-tier response cache, and a usage row for every
request.

It speaks the OpenAI Chat Completions API, streaming and not, and translates
to Anthropic's Messages API or to any OpenAI-compatible upstream. It is
stdlib-first: `net/http` with `http.ServeMux`, `log/slog`, plain SQL
migrations. The only dependencies are `pgx`, `pgvector-go` and `yaml.v3`.

Every number below comes from a committed benchmark run in
[`results/`](results/), produced by [`scripts/bench.sh`](scripts/bench.sh).
Nothing here is an estimate.

---

## Quickstart

```bash
docker compose up --build -d --wait
```

That brings up Postgres (with pgvector), a mock provider that speaks both
wire formats, and the gateway on `:8080`. Migrations run at startup. There
are no other steps.

Mint a key — this is the only way to get one, and the plaintext is printed
once:

```bash
KEY=$(docker compose exec -T gateway /app keys create --name demo)
```

Non-streaming:

```bash
curl -sS http://localhost:8080/v1/chat/completions \
  -H "Authorization: Bearer $KEY" -H 'Content-Type: application/json' \
  -d '{"model":"gpt-4o-mini","messages":[{"role":"user","content":"hello"}],"max_tokens":16}'
```

Streaming (`-N` stops curl buffering, so you see chunks as they arrive):

```bash
curl -sS -N http://localhost:8080/v1/chat/completions \
  -H "Authorization: Bearer $KEY" -H 'Content-Type: application/json' \
  -d '{"model":"gpt-4o-mini","stream":true,"stream_options":{"include_usage":true},
       "messages":[{"role":"user","content":"hello"}],"max_tokens":16}'
```

Every response carries `x-llmgw-provider`, `x-llmgw-attempts` and
`x-llmgw-cache`, so you can see which upstream served it, how many tries it
took, and what the cache did.

`./scripts/smoke.sh` exercises all of the above against the running stack
and asserts on the usage rows in Postgres.

---

## Architecture

```mermaid
flowchart TB
    client([Client]):::ext

    subgraph gw["llmgw process"]
        direction TB
        mw["RequestID + access log<br/><i>middleware</i>"]
        auth["Auth<br/><i>SHA-256 key lookup</i>"]
        limit["Rate limit<br/><i>per-key RPM + TPM buckets</i>"]
        cache["Cache lookup<br/><i>exact hash, then semantic</i>"]
        attempt["Attempt loop<br/><i>retry · failover · breaker</i>"]
        adapters["Provider adapters<br/><i>OpenAI-compatible · Anthropic</i>"]
        record["Usage record<br/><i>sync, detached context</i>"]
        janitors["Background: cache writer,<br/>cache janitor, bucket janitor"]
    end

    subgraph up["Upstreams"]
        openai([OpenAI-compatible]):::ext
        anthropic([Anthropic Messages]):::ext
        embed([Embeddings]):::ext
    end

    pg[("Postgres 16 + pgvector<br/>api_keys · usage_events · cache_entries")]:::db

    client -->|"POST /v1/chat/completions"| mw --> auth --> limit --> cache
    cache -->|"hit: serve, refund TPM"| record
    cache -->|miss| attempt --> adapters
    adapters --> openai & anthropic
    cache -.->|"embed once per exact miss"| embed
    adapters -->|"response / SSE chunks"| record
    record -->|"200 / SSE / error JSON"| client

    auth -.-> pg
    cache -.->|"ANN + exact lookup"| pg
    record -.-> pg
    janitors -.->|"queued writes, expiry sweep"| pg

    classDef ext fill:#eef,stroke:#88a
    classDef db fill:#efe,stroke:#8a8
```

The request path is a straight line: authenticate, admit, consult the cache,
then the attempt loop. Postgres is on the request path twice (the key lookup
and the usage write) and a third time when the cache is enabled. The only
long-lived goroutines are the HTTP server, the rate-limiter janitor, and the
cache's writer and janitor; all of them are owned by `main`, cancelled after
the server stops, and waited for.

---

## Design

Each item links to the decision record, which states the alternative that was
rejected and why.

**The canonical internal type is the OpenAI wire shape**, and adapters
translate at the edge. A provider-neutral middle format would have doubled
the number of places a parameter can be silently dropped.
[#1](docs/DECISIONS.md)

**Unsupported parameters are rejected, never dropped.** `tools`,
`response_format`, `n != 1` and unknown fields produce a 400 naming the
parameter. Silently dropping them produces wrong answers that look right.
[#2](docs/DECISIONS.md)

**Upstream errors never leak.** One mapping point turns every provider
failure into OpenAI-shaped JSON: an upstream 401 is *our* credential problem
and becomes a 500, an upstream 400 is *our* translation bug and becomes a
502. Provider message text goes to the log, not the client.
[#3](docs/DECISIONS.md)

**Streaming is a synchronous pull loop** in the handler's own goroutine — read
one upstream event, write one client event, flush. No producer goroutine, no
channel, no buffer: backpressure and cancellation both fall out of the two
blocking calls sharing the request context. [#6](docs/DECISIONS.md)

**The streaming commit point is the first content-bearing chunk.** Both
providers send a role announcement before any token, and overload errors
routinely arrive after it, so committing on the upstream 2xx would make the
commonest pre-token failure impossible to fail over. At most one chunk is
held. After the headers are written, no retry — ever.
[#7](docs/DECISIONS.md), [#21](docs/DECISIONS.md)

**API keys are SHA-256 hashed**, looked up once per request with no cache, so
revocation takes effect on the next request. [#11](docs/DECISIONS.md)

**Rate limiting is two gauges under one mutex per key**, refilled lazily from
elapsed time rather than by a ticker goroutine per key. TPM reserves
`prompt estimate + max_tokens` up front and reconciles once against the real
count; an overrun becomes debt floored at one minute's capacity, because a
429 issued *after* a 200 tells the client nothing it can act on.
[#14](docs/DECISIONS.md), [#16](docs/DECISIONS.md)

**Models are ordered target chains.** A fallback that runs a *different*
model must declare `cross_model: true`, and the response then reports the
model that actually served it. Nothing silently answers `claude-sonnet-5`
with `gpt-4o`. [#19](docs/DECISIONS.md)

**Errors are classified into three classes** — retry-same, failover-only,
fatal — because a boolean cannot express "don't retry here, but do try
elsewhere", which is exactly the 401 and malformed-response cases. A request
that timed out may already have been billed upstream; retrying is the
accepted trade. [#20](docs/DECISIONS.md)

**The circuit breaker is per `(provider, upstream_model)`**, with a single
half-open probe. A fatal-class error counts as *success*: the target answered,
it just answered something we cannot use. [#23](docs/DECISIONS.md)

**The cache is two tiers, scoped per API key.** An exact hash of the
canonical parameters and messages first; only on a miss does it pay for an
embedding and run an ANN lookup. The key scope is not an optimisation — a
shared cache would leak one tenant's answers to another. The cache may never
fail a request: any error bypasses it and the response says so.
[#24](docs/DECISIONS.md), [#26](docs/DECISIONS.md), [#28](docs/DECISIONS.md)

**Usage is written synchronously after the response**, on
`context.WithoutCancel`, so a client that disconnects cannot abort its own
accounting and a shutdown drain covers the write. Token counts are
provider-reported where possible; anything estimated is stored flagged as
estimated. [#9](docs/DECISIONS.md), [#10](docs/DECISIONS.md)

**Shutdown drains, then cancels.** `Server.Shutdown` waits for handlers up to
a deadline; past it, the base context every request derives from is cancelled,
which propagates to in-flight upstream calls. [#5](docs/DECISIONS.md)

---

## Benchmarks

### Method, before the numbers

**Open loop.** The load generator ([`cmd/loadgen`](cmd/loadgen), stdlib only)
fixes the arrival schedule up front and issues each request at its slot
regardless of how many are in flight, measuring latency from the *intended*
send time. A closed-loop generator sends the next request only after the
previous one returns, so during a stall it issues nothing — the slow requests
a real client population would have experienced never enter the sample. That
is coordinated omission, and it makes a measured tail look better than the
real one. [`openloop_test.go`](cmd/loadgen/openloop_test.go) measures the same
stalling handler both ways as a regression test for exactly that.

**Two different measurements of "added latency".** The external one is
gateway versus straight-to-mock at identical upstream settings — a difference
of percentiles computed over two *different* sets of requests, which is not
the percentile of per-request differences. The internal one is paired: per
request, the gateway records handler wall time minus time blocked upstream
minus retry backoff, at microsecond resolution. Percentiles over that are
percentiles of real per-request overhead. Postgres counts as gateway
overhead, because the client waits for it; the embedding call counts as
upstream; deliberate retry backoff counts as neither.

**Exact percentiles.** Every sample is kept and sorted — nearest rank, no
interpolation, no histogram buckets — so every number printed is a value that
actually occurred.

**Environment.** Intel Core 5 210H (12 logical), Go 1.26, Linux 7.0.12.
Services are pinned to whole physical cores so the generator cannot steal CPU
from what it measures: gateway 2 cores, mock 2, Postgres **1**, generator the
rest. The usage writer and cache janitor stay running. 3 repetitions of 60 s
per scenario after a 10 s discarded warmup; the median of each percentile is
reported with its spread. A run whose scheduling lag p99 exceeded 2 ms was
marked invalid and re-run, not quietly averaged in.

**The upstream is a mock** with fixed, zero-jitter latency: 25 ms for a chat
completion, 25 ms to first token and 5 ms per chunk when streaming, 20 ms for
an embedding. That is far faster than any real model, deliberately — it makes
the gateway's own overhead a large, measurable fraction. Read the numbers
accordingly (see [Caveats](#caveats)).

### Added latency, non-streaming (200 req/s)

| | p50 | p95 | p99 | max |
|---|---|---|---|---|
| direct to mock | 26.3 ms | 27.2 ms | 27.6 ms | 32.7 ms |
| through gateway | 27.7 ms | 28.9 ms | 29.2 ms | 34.7 ms |
| **added** (difference of percentiles) | **1.4 ms** | 1.6 ms | 1.6 ms | 1.9 ms |

### Gateway-side overhead, paired per request

| scenario | overhead p50 | p95 | p99 | of which: usage write p50 |
|---|---|---|---|---|
| `gw-json` (200 req/s) | **973 µs** | 1.2 ms | 1.7 ms | 879 µs |
| `gw-stream` (100 req/s) | 2.6 ms | 3.4 ms | 4.4 ms | 749 µs |
| `cache-exact-hit` (400 req/s) | 751 µs | 1.0 ms | 2.6 ms | 529 µs |
| `limiter-manykeys` (400 req/s) | 541 µs | 803 µs | 1.5 ms | 472 µs |

The single largest component of the gateway's own overhead is the
**synchronous Postgres usage write** — roughly 0.5–0.9 ms of it. Everything
else the gateway does per request (decode, auth lookup, limiter, routing,
translation, response write) is on the order of 100 µs.

A CPU profile under load (`results/cpu-top.txt`) agrees: at 200 req/s the
gateway sits at **13 % CPU utilisation**, with raw socket syscalls the largest
flat cost (21.8 %), the upstream client path 17 % cumulative, the usage write
8.5 %, and request JSON decoding 6.2 %. It is an I/O path, not a compute path.

### Streaming (100 req/s)

| metric | direct | gateway | added p50 | added p99 |
|---|---|---|---|---|
| time to first token | 26.6 ms | 28.1 ms | **1.5 ms** | 2.5 ms |
| inter-chunk delay | 5.6 ms | 5.7 ms | **53 µs** | 99 µs |
| time to last byte | 381.2 ms | 383.3 ms | 2.1 ms | 1.6 ms |

Per-chunk cost is the number that matters for a 1000-token response, and the
pull loop adds tens of microseconds to it.

### Cache

| scenario | index rows | p50 | p95 | p99 | cache bypassed |
|---|---|---|---|---|---|
| exact hit (400 req/s) | 0 | **1.3 ms** | 1.9 ms | 3.2 ms | 0 % |
| miss, incl. embedding (100 req/s) | 2 | 330.3 ms | 449.3 ms | 483.5 ms | 12 % |

An exact hit costs 1.3 ms end to end, makes no upstream call and pays for no
embedding. The miss path is a different story: it should cost the 25 ms
completion plus the 20 ms embedding, and instead costs 330 ms at 100 req/s
with 12 % of lookups already timing out. The reason is below, and it is not
the gateway.

**Every cache row carries an index-size column** because the number of rows
in `cache_entries` turned out to matter more than the arrival rate, and a
latency measured without it is not reproducible. An earlier version of these
benchmarks reported the semantic tier serving 100 % of requests at 50 req/s
in 27 ms, and the identical scenario at 376 ms an hour later, purely because
earlier scenarios had left rows behind.

#### The semantic tier: rate is not the variable, index size is

Every request is a paraphrase of one cached entry, so a working tier serves
100 % semantic hits. Sweeping arrival rate at two index sizes:

| rate | index rows | p50 | gateway overhead p50 | semantic hits | cache bypassed |
|---|---|---|---|---|---|
| 25/s | 1 | 29.4 ms | 4.5 ms | 100 % | 0 % |
| 50/s | 2 | 26.3 ms | 2.3 ms | 100 % | 0 % |
| 100/s | 2 | 24.8 ms | 1.7 ms | 100 % | 0 % |
| 200/s | 2 | **23.8 ms** | 1.3 ms | **100 %** | **0 %** |
| 50/s | **4,106** | 376.2 ms | 227.5 ms | 30 % | **70 %** |
| 200/s | **4,623** | 668.0 ms | 473.2 ms | 3 % | **97 %** |

The two large-index rows are **before** migration 0005. After it, the same
runs give 198.8 ms at 50/s and 379.2 ms at 200/s; see below.

Against a near-empty index the tier is fine at every rate tested — 200 req/s
at 23.8 ms with a 100 % hit rate, *faster* than the same scenario at 25 req/s
(that difference is Postgres warming, not load). Against roughly four
thousand rows it is unusable at 50 req/s. Arrival rate was never the
constraint.

#### Why: row width, not the query shape

Four thousand rows is a tiny index, so that result deserved an explanation
rather than a shrug. Phase 8 chased it down, and the first answer was wrong.

`ORDER BY embedding <=> $1 LIMIT 1` applies the LIMIT *above* the scan, and
that limit never reaches the index path's cost estimate: Postgres prices the
vector index as if it will return **every row the WHERE clause matches**, and
prices that imagined work as heap fetches. So the width of the row decides
whether the index is used — while the sequential scan's real cost, detoasting
N vectors and computing N 1536-dimension distances, is costed at almost
nothing, because neither detoasting nor the distance operator is charged
honestly.

Isolated on the benchmark's own table — 3,748 entries, one `key_id`,
*identical vectors and an identical HNSW index in both arms*, the only
difference being where the response JSON lives:

| `cache_entries` | heap | plan chosen | time |
|---|---|---|---|
| with `response`/`usage` | 572 pages | Seq Scan | 26.9 ms |
| payload in a side table | 125 pages | **HNSW Index Scan** | **1.5 ms** |

Five other fixes were measured and none of them moves the decision, because
none changes the estimated row count on the index path: `REINDEX` (the index
is not bloated — a fresh build is the same size to the byte),
`cosine_distance COST 100`, `hnsw.iterative_scan = off`, rewriting the query
as a CTE or subquery with an inner `LIMIT`, and `SET STORAGE EXTERNAL`.

**The fix** ([migration 0005](internal/store/migrations/0005_cache_payload_split.sql),
[#41](docs/DECISIONS.md)) moves `response` and `usage` into a `cache_payloads`
side table. The ordering scan touches only the narrow table; the winning row's
payload is one primary-key lookup. The vector query itself is unchanged.
Measured end to end on the same stack, same scenario, same rates, ~3,700
entries both times:

| rate | before | after | internal overhead | the lookup itself |
|---|---|---|---|---|
| 50/s | 376.7 ms | **198.8 ms** | 227.5 → 122.8 ms | 26.9 → **1.9 ms** |
| 200/s | 704.2 ms | **379.2 ms** | 486.5 → 241.6 ms | planner now picks HNSW |

Writes cost about 2 % more (`cache-miss` 335.2 → 342.5 ms p50), since each
write now inserts two rows. That is paid on misses only.

**This is not the whole ceiling, and the earlier version of this section
claimed it was.** 122.8 ms of internal time against a 1.9 ms lookup does not
add up: at 200/s the tier serves 23.8 ms against a two-row table and 379.2 ms
against 3,694 rows, and the isolated lookup difference comes nowhere near
explaining that gap. Something still scales with index size under concurrency
— most likely HNSW scan CPU on the single physical core this stack pins
Postgres to, and the four Postgres round trips each request makes (exact
lookup, semantic lookup, `hit_count` UPDATE, synchronous usage INSERT). That
is open, and it is recorded as open rather than folded into the fix above.

**The bypass behaviour is the design working.** The cache may never fail a
request ([#26](docs/DECISIONS.md)), so when lookups exceed
`cache.lookup_timeout` it stops answering and lets every request through to
the provider — correct, and useless. That is the right failure mode at the
wrong operating point, which is why the bypass column sits next to every
latency here: a number measured while the cache was giving up is not a
measurement of that tier.

### Failover (100 req/s)

Primary returns 503 for the whole run; the chain retries once, then fails
over to a second provider running a different model.

| p50 | p95 | p99 | attempts | served by |
|---|---|---|---|---|
| 131.4 ms | 220.3 ms | 228.6 ms | 3 per request | fallback, 100 % |

Of that, **101 ms p50 is deliberate retry backoff** (full jitter over a
200 ms base). The gateway's own overhead across three upstream attempts is
1.5 ms p50. Failover cost is a policy choice, not an implementation cost.

### Rate limiter

| scenario | p50 | p99 | overhead p50 |
|---|---|---|---|
| all load on one key (400 req/s) | 27.5 ms | 29.0 ms | 870 µs |
| spread over 16 keys (400 req/s) | 26.8 ms | 28.6 ms | 541 µs |

Microbenchmarks isolate it further (median of 10 runs,
[`results/micro.txt`](results/micro.txt)): `Reserve` is **311 ns** on one hot
key and **213 ns** across many, one allocation; the breaker's `Allow` is
**46 ns** closed and **74 ns** open; the SSE reader parses a 64-chunk stream
in **14.4 µs**; Anthropic request translation is **254 ns**, or 2.8 µs
including JSON marshalling.

### Throughput

Closed loop, rising worker counts. Latencies here are service times and
understate the tail; throughput is the column that matters.

| workers | gateway | direct to mock |
|---|---|---|
| 16 | 474 req/s | 591 req/s |
| 32 | 907 req/s | 1190 req/s |
| 64 | 1995 req/s | 2414 req/s |
| 128 | **4337 req/s** | 4837 req/s |

**No saturation point was found.** At 128 workers there were no errors and
p99 had not degraded; the gateway was at ~90 % of what the mock alone
sustains on the same machine. So this is a lower bound — 4337 req/s on two
cores — and pushing further would mostly measure the mock, not the gateway.
Claiming a saturation point here would be an invention.

### Cache hit rate under a Zipf workload — not measurable yet

The intended measurement: a mix of verbatim repeats, near-duplicate
paraphrases and one-offs over a 1000-prompt corpus (`s = 1.1`) — 20 % unique,
20 % paraphrase, 60 % repeat — giving an expected hit rate of 80 %, to be
compared against what the gateway actually serves.

**It was not measurable on this hardware when these numbers were taken.** At
200 req/s the run bypassed 85 % of its lookups, dropped 5,419 cache writes
because the writer could not keep up with the database, and therefore recorded
a **0 % hit rate** — not because the cache logic is wrong, but because nothing
ever got stored and nothing could be looked up in time. A Zipf workload writes
as it goes, so it pushed its own index past the point where the lookup fitted
inside `cache.lookup_timeout`, and then degraded itself.

Publishing "0 %" as a hit rate would be as misleading as publishing the
49–57 % an earlier, uncontrolled run produced, so it is not published.
Migration 0005 removes the plan defect that caused most of those bypasses,
but this scenario **has not been re-run since**, and the second bottleneck
above is still there — so the honest statement remains that this number is
not yet measured, rather than that it is blocked.

Worth stating regardless: **a cache hit rate is a property of the workload,
not of the system.** A different mix of repeats and one-offs moves it anywhere
between 0 and ~1 without a line of gateway code changing. The value of the
comparison is agreement with the generator's own distribution, never the
percentage on its own.

### Caveats

* **These numbers measure gateway overhead, not gateway latency.** The
  upstream is a mock answering in 25 ms. A real provider takes hundreds of
  milliseconds to several seconds, so ~1 ms of added latency is roughly
  **0.1–0.5 %** of a real request. That framing, not the absolute
  millisecond, is the honest way to read every table here.
* **One machine.** Client, gateway, mock and database share a laptop, pinned
  to separate physical cores. A real deployment does not put Postgres on one
  core next to the gateway. That said, the cache ceiling above is *not* only
  a consequence of that: a lookup taking 28 ms to scan 4,623 rows would be
  slow on any hardware, and the same query using the index takes 2 ms. The
  scan is fixed (#41); the residual ceiling may well be this topology.
* **The cache scenarios were run from a wiped database in a fixed order**, and
  each records the `cache_entries` row count it started from. Cache numbers
  taken without that control are not reproducible, which is how the ceiling
  was found in the first place.
* **Postgres is the binding constraint on every cache-enabled path**, and the
  synchronous usage write is the largest single component of gateway
  overhead. Both are deliberate designs ([#9](docs/DECISIONS.md)), both are
  the first things to change at scale.
* **The results were produced from a working tree that matched the committed
  code but was not itself committed** — the results files record
  `git_dirty: true` and cite the preceding commit. The code that produced
  them is what is in the repository now.
* **No saturation point**, as above.
* **The Zipf hit-rate scenario has not been re-measured** since migration
  0005 fixed the lookup plan; the 0 % above is from before the fix and is
  reported, not published as a hit rate.
* Run to reproduce: `./scripts/bench.sh` (about 95 minutes), or
  `./scripts/bench.sh --smoke` for a 3-second-per-scenario shape check.

---

## Semantic cache threshold

The semantic tier serves a cached answer when cosine similarity to a stored
entry is at or above a per-model threshold. Too low and it answers a question
it was never asked; too high and it never fires.
[`scripts/eval-threshold`](scripts/eval-threshold) is the measurement: 42
labelled pairs — paraphrases that must hit, and near-miss prompts differing by
a number, a negation or a named entity that must *not* — each embedded exactly
the way the gateway embeds a request, scored at every threshold from 0.80 to
0.99. The rule it answers: a cache must never serve a wrong answer, so take
the lowest threshold with no false hits, then see what recall survives.

It has been run against `gemini-embedding-001` (via Google's
OpenAI-compatible endpoint, default dimensions, no task type). Full output:
[`results/threshold-eval.txt`](results/threshold-eval.txt).

| threshold | precision | recall | F1 | false hits | missed |
|---|---|---|---|---|---|
| 0.90 | 0.515 | 1.000 | 0.680 | 16 | 0 |
| 0.93 | 0.607 | 1.000 | 0.756 | 11 | 0 |
| **0.95** (shipped default) | 0.810 | 1.000 | 0.895 | **4** | 0 |
| 0.97 | 0.895 | 1.000 | 0.944 | 2 | 0 |
| 0.98 | 0.923 | 0.706 | 0.800 | 1 | 5 |
| 0.99 | 1.000 | 0.176 | 0.300 | **0** | 14 |

**With this model there is no good threshold.** The first value with zero
false hits is 0.99, and there recall is 17.6 % — it would serve 3 of 17
genuine paraphrases and miss the rest. At the shipped 0.95 it catches every
paraphrase and also serves four wrong answers.

The reason is visible in the raw similarities: this model compresses
everything near 1.0, and meaning-changing edits score *higher* than real
paraphrases.

| pair | same question? | similarity |
|---|---|---|
| "Set a reminder for 9am tomorrow" / "…for **9pm** tomorrow" | **no** | 0.9870 |
| "Increase the timeout to 30 seconds" / "…to **60** seconds" | **no** | 0.9790 |
| "Translate 'good morning' into Spanish" / "How do you say 'good morning' in Spanish?" | yes | 0.9735 |
| "Increase the timeout to 30 s" / "**Decrease** the timeout to 30 s" | **no** | 0.9514 |

A 9am alarm and a 9pm alarm are more similar to this embedding model than two
genuine phrasings of the same translation request. No scalar cut-off can
separate those, so for a cache that must not answer the wrong question, this
model — in this configuration — is unusable. Gemini's native API exposes a
`task_type` (and recommends normalisation for reduced dimensions); the
OpenAI-compatible endpoint used here exposes neither, so this characterises
that configuration rather than the model's ceiling.

**What this means for the shipped default.** `config.yaml` ships `0.95` and
that value is **still unmeasured for `text-embedding-3-small`**, which is the
model it names. What the run above establishes is stronger than a number: a
threshold guessed without measurement is not conservative, it is unknown —
0.95 looked safe and produced four wrong answers on a 42-pair set. Before
enabling the semantic tier on any embedding model, run this script against
that model and read the false-hit column.

```bash
OPENAI_API_KEY=... go run ./scripts/eval-threshold
```

Any OpenAI-compatible endpoint works via `-embeddings-url`, `-key-env` and
`-delay` (for free-tier rate limits). [#30](docs/DECISIONS.md),
[#36](docs/DECISIONS.md)

## Limitations

These are design boundaries, not bugs. Each was a deliberate choice with a
recorded alternative.

* **Single replica.** The rate limiter is in-process, so N replicas each
  enforce the full limit and a key can get up to N× its quota.
  [#14](docs/DECISIONS.md)
* **The circuit breaker is per process too.** Each replica learns a provider
  is down separately.
* **Benchmarks are against a mock**, on one machine. Real provider latency,
  jitter and failure modes are not represented.
* **Tokens on a cancelled stream are estimated**, at ~4 characters per token,
  and stored flagged `usage_source = 'estimated'`. Billing code can treat
  those rows differently; the flag is the point, not the accuracy.
  [#10](docs/DECISIONS.md)
* **A timed-out request may be double-billed upstream.** It may have been
  processed after we gave up; retrying is safe semantically but not
  financially. Accepted, and recorded. [#20](docs/DECISIONS.md)
* **The semantic threshold is unmeasured for the model config.yaml names**,
  and the one model it *has* been measured against has no usable threshold at
  all (above). The tier should be treated as off by default until measured
  per model.
* **No request coalescing.** Ten identical concurrent misses make ten
  upstream calls.
* **The semantic tier still slows down as its index grows**, though far less
  than before migration 0005 fixed the query plan. The remaining cause is
  unidentified and is the first thing listed under
  [what I would do differently](#what-i-would-do-differently-at-scale).
* **The admin surface is thin**: `/healthz` is the only public endpoint;
  expvar and pprof are on the optional `LLMGW_ADMIN_ADDR` listener, which
  compose binds to loopback. No metrics exporter, no tracing, and no
  authentication on the admin listener itself — it is protected by where
  it is bound, which is enough for one host and not for a cluster.

## What I would do differently at scale

* **Distributed rate limiting.** One Redis `EVAL` per request implementing
  GCRA, checking requests and tokens atomically — about 0.2 ms, one more
  dependency and one more failure mode, and the only correct answer for a
  multi-replica multi-tenant deployment. The alternative, per-replica shares
  of the limit, needs no coordination but under-admits whenever traffic is
  skewed. [#14](docs/DECISIONS.md)
* **Request coalescing.** A singleflight keyed by the cache's request hash
  would collapse a thundering herd of identical misses into one upstream
  call. It changes failure semantics — one upstream error becomes N client
  errors — which is why it was left out rather than half-done.
* **Move the usage pipeline off the request path.** The benchmarks above
  make this the clearest win: the synchronous write is most of the gateway's
  per-request overhead. A durable local queue drained by a batching writer
  removes it, at the cost of a flush-on-shutdown path and a window where a
  crash loses rows. That trade only becomes worth it at a scale this project
  does not claim.
* **Time-partition `usage_events`.** It is an append-only time series that
  grows forever; monthly partitions make retention a `DROP TABLE` instead of
  a `DELETE` that fights the vacuum.
* **Find the semantic tier's remaining ceiling.** The plan defect is fixed
  (migration 0005, [#41](docs/DECISIONS.md)): the lookup went from a 26.9 ms
  sequential scan to a 1.9 ms HNSW index scan and the tier's p50 roughly
  halved at both rates. But 122.8 ms of internal time against a 1.9 ms lookup
  says something else scales with index size under concurrency, and that is
  not yet identified. The two candidates worth instrumenting first are HNSW
  scan CPU on the single core this stack gives Postgres, and the four
  round trips every cached request makes — exact lookup, semantic lookup,
  `hit_count` UPDATE, synchronous usage INSERT — of which the last two could
  be batched or deferred. At real scale, beyond that: partition the vector
  table by key so the tenant filter becomes a partition rather than a
  predicate, or move vectors to a store where a tenant is a namespace.
* **OpenTelemetry tracing.** Request IDs thread through the logs already;
  spans across gateway → provider → database would turn "the p99 is 40 ms"
  into "the p99 is 40 ms and here is which hop owns it".
* **Per-provider connection pool tuning.** One shared transport serves every
  upstream today. Different providers have different keep-alive behaviour
  and concurrency limits, and a slow one should not starve the pool of a fast
  one.
* **Reconcile usage against provider invoices.** The gateway's numbers are
  its own view; retried and timed-out requests mean the provider's bill can
  legitimately differ. A monthly reconciliation job turns that from a
  surprise into a known, measured delta.

## Definition-of-done check

`docker compose up` has to work on a machine that has never seen this project.
Verified by cloning into an empty temporary directory, with all volumes
destroyed first, and running nothing but the two documented commands:

```console
$ docker compose down -v
 Volume llm_gate_pgdata  Removed
 Network llm_gate_default  Removed

$ git clone <repo> /tmp/tmp.lgkoV8Sde4/llmgw && cd /tmp/tmp.lgkoV8Sde4/llmgw
$ docker compose up --build -d --wait
 Container llmgw-postgres-1      Healthy
 Container llmgw-mockprovider-1  Healthy
 Container llmgw-gateway-1       Healthy

$ ./scripts/smoke.sh
status: 200
{"id":"chatcmpl-...","object":"chat.completion",...,"usage":{"prompt_tokens":3,"completion_tokens":8,"total_tokens":11}}
cache status: 200 x-llmgw-cache: exact-hit x-llmgw-provider: cache x-llmgw-attempts: 0
semantic status: 200 x-llmgw-cache: semantic-hit x-llmgw-cache-similarity: 0.9700
stream status: 200
rate limit statuses: 200 200 429
failover status: 200 x-llmgw-attempts: 3 x-llmgw-provider: anthropic-mock
breaker status: 200 x-llmgw-attempts: 1 x-llmgw-provider: anthropic-mock  primary calls before/after: 11 11

     request_id     |    provider    |      upstream_model       | attempts | stream |    status    | prompt_tokens | completion_tokens | usage_source | latency_ms | ttft_ms
--------------------+----------------+---------------------------+----------+--------+--------------+---------------+-------------------+--------------+------------+---------
 smoke-1            | openai-mock    | gpt-4o-mini               |        1 | f      | completed    |             3 |                 8 | provider     |          3 |
 smoke-cache-hit    | cache          |                           |        0 | f      | cache_hit    |             0 |                 0 | provider     |          0 |
 smoke-cache-stream | cache          |                           |        0 | t      | cache_hit    |             0 |                 0 | provider     |          0 |       0
 smoke-sem-miss     | openai-mock    | gpt-4o-mini               |        1 | f      | completed    |             4 |                 8 | provider     |          1 |
 smoke-sem-hit      | cache          |                           |        0 | f      | cache_hit    |             0 |                 0 | provider     |          2 |
 smoke-3            | anthropic-mock | claude-sonnet-5           |        1 | f      | completed    |             1 |                 8 | provider     |          0 |
 smoke-2            | openai-mock    | gpt-4o-mini               |        1 | t      | completed    |             1 |                 8 | provider     |          2 |       2
 smoke-rl-1         | openai-mock    | gpt-4o-mini               |        1 | f      | completed    |             1 |                 8 | provider     |          2 |
 smoke-rl-2         | cache          |                           |        0 | f      | cache_hit    |             0 |                 0 | provider     |          0 |
 smoke-rl-3         | openai-mock    | gpt-4o-mini               |        0 | f      | rate_limited |             0 |                 0 | estimated    |          0 |
 smoke-failover     | anthropic-mock | claude-haiku-4-5-20251001 |        3 | f      | completed    |             1 |                 8 | provider     |         72 |
 smoke-br-1         | anthropic-mock | claude-haiku-4-5-20251001 |        3 | f      | completed    |             1 |                 8 | provider     |         62 |
 smoke-br-2         | anthropic-mock | claude-haiku-4-5-20251001 |        2 | f      | completed    |             1 |                 8 | provider     |        129 |
 smoke-br-3         | anthropic-mock | claude-haiku-4-5-20251001 |        1 | f      | completed    |             1 |                 8 | provider     |          2 |
 smoke-breaker      | anthropic-mock | claude-haiku-4-5-20251001 |        1 | f      | completed    |             1 |                 8 | provider     |          1 |
(15 rows)

SMOKE OK
```

Every row above is a live assertion, not a printout: the script fails if the
cache does not report a hit on the second identical request, if the
semantic hit's similarity is not 0.97, if the third request under an `rpm: 2`
key is not a 429, if the failover response is not served by the second
provider after three attempts, or if the open breaker's primary receives a
single further call.

---

## Development

```bash
make verify   # lint, unit tests, integration tests, compose smoke test
```

The suites, in order of what they need:

| command | needs |
|---|---|
| `make lint` | nothing; gofmt, `go vet`, golangci-lint (pinned binary, not a module dep) |
| `make unit` | nothing; `go test -race ./...` |
| `make fuzz` | nothing; 30s per fuzz target, the same as CI |
| `./scripts/integration.sh` | Postgres; starts compose unless `LLMGW_TEST_DATABASE_URL` is set |
| `./scripts/smoke.sh` | the full compose stack |
| `./scripts/bench.sh` | the pinned bench stack; writes `results/` |

Every push runs all of these on GitHub Actions, including the compose path,
so the badge above covers the same commands rather than a subset of them.
CI invokes the committed scripts; the only thing it substitutes is where
Postgres comes from (a service container instead of compose).

Tests that need a database are behind a build tag and `t.Fatal` when
`LLMGW_TEST_DATABASE_URL` is unset — they never skip, because a skip is
silent in aggregate output and rots unnoticed. [#13](docs/DECISIONS.md)
CI enforces that too: [`scripts/gotest.sh`](scripts/gotest.sh) parses
`go test -json` and fails on any skipped test.

Three fuzz targets run for 30s each on every push: the SSE reader, the
SSE writer/reader round trip, and OpenAI request decoding. The round-trip
target found a real defect in the SSE writer during Phase 8
([#38](docs/DECISIONS.md)).

Configuration is `config.yaml` for providers, models, retry, breaker and
cache policy; environment variables for everything operational
(`LLMGW_ADDR`, `LLMGW_DATABASE_URL`, `LLMGW_DRAIN_TIMEOUT`,
`LLMGW_WRITE_TIMEOUT`, `LLMGW_ADMIN_ADDR`, `LLMGW_BENCH_METRICS`).

[`docs/DECISIONS.md`](docs/DECISIONS.md) is the design record: 41 entries,
each with the context, the decision, the alternative that was rejected, and
the consequences. It is the best place to start reading.

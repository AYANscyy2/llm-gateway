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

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

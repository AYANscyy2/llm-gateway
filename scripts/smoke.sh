#!/usr/bin/env bash
# End-to-end check against the composed stack: creates an API key, does one
# non-streaming and one streaming request, verifies auth is enforced and a
# usage row landed in Postgres.
set -euo pipefail

GW="${GW:-http://localhost:8080}"
COMPOSE="${COMPOSE:-docker compose}"

# Breaker and limiter state is in-memory; a gateway left running from an
# earlier run (e.g. an open breaker inside its cooldown) would change the
# outcomes asserted below, so start from a fresh process.
$COMPOSE restart gateway >/dev/null 2>&1 || true

for _ in $(seq 1 30); do
  if curl -fsS "$GW/healthz" >/dev/null 2>&1; then break; fi
  sleep 1
done
curl -fsS "$GW/healthz" >/dev/null || { echo "gateway not healthy at $GW"; exit 1; }

# A mock left running from an earlier run may still hold a script; an empty
# step list replaces it.
MOCK="${MOCK:-http://localhost:9090}"
curl -fsS -X POST "$MOCK/mock/scripts" -H 'Content-Type: application/json' \
  -d '{"model":"gpt-4o-mini","steps":[]}' >/dev/null || { echo "mock not reachable at $MOCK"; exit 1; }

# Rows from an earlier run would double the counts asserted below.
$COMPOSE exec -T postgres psql -U llmgw -d llmgw -qc "DELETE FROM usage_events WHERE request_id LIKE 'smoke-%'" >/dev/null

KEY=$($COMPOSE exec -T gateway /app keys create --name smoke 2>/dev/null)
[[ "$KEY" == llmgw_* ]] || { echo "FAIL: key creation returned '$KEY'"; exit 1; }
AUTH="Authorization: Bearer $KEY"

hdrs=$(mktemp); body=$(mktemp); trap 'rm -f "$hdrs" "$body"' EXIT

# --- auth enforced ---
status=$(curl -sS -o "$body" -w '%{http_code}' -H 'Content-Type: application/json' \
  -d '{"model":"gpt-4o-mini","messages":[{"role":"user","content":"x"}]}' "$GW/v1/chat/completions")
[ "$status" = "401" ] && grep -q '"type":"authentication_error"' "$body" || { echo "FAIL: expected 401 without key: $status $(cat "$body")"; exit 1; }

# --- non-streaming ---
status=$(curl -sS -o "$body" -D "$hdrs" -w '%{http_code}' \
  -H 'Content-Type: application/json' -H "$AUTH" \
  -H 'X-Request-ID: smoke-1' \
  -d '{"model":"gpt-4o-mini","messages":[{"role":"system","content":"be brief"},{"role":"user","content":"hello"}],"max_tokens":16}' \
  "$GW/v1/chat/completions")

echo "status: $status"
cat "$body"; echo

[ "$status" = "200" ] || { echo "FAIL: expected 200"; exit 1; }
grep -qi '^x-request-id: smoke-1' "$hdrs" || { echo "FAIL: X-Request-ID not echoed"; exit 1; }
grep -q '"object":"chat.completion"' "$body" || { echo "FAIL: not a chat.completion"; exit 1; }
grep -q '"total_tokens":' "$body" || { echo "FAIL: usage missing"; exit 1; }
grep -q '"finish_reason":"stop"' "$body" || { echo "FAIL: finish_reason"; exit 1; }
grep -q '"model":"gpt-4o-mini"' "$body" || { echo "FAIL: response model"; exit 1; }
grep -qi '^x-llmgw-provider: openai-mock' "$hdrs" || { echo "FAIL: gpt-4o-mini should be served by openai-mock"; exit 1; }
grep -qi '^x-llmgw-attempts: 1' "$hdrs" || { echo "FAIL: x-llmgw-attempts"; exit 1; }
grep -qi '^x-llmgw-cache: miss' "$hdrs" || { echo "FAIL: first request should be a cache miss"; exit 1; }

# --- cache: the same request again is an exact hit served without an
# upstream call, with a fresh id; the write is async so allow a moment ---
first_id=$(grep -o '"id":"[^"]*"' "$body" | head -1)
for _ in $(seq 1 20); do
  status=$(curl -sS -o "$body" -D "$hdrs" -w '%{http_code}' -H 'Content-Type: application/json' -H "$AUTH" \
    -H 'X-Request-ID: smoke-cache-hit' \
    -d '{"model":"gpt-4o-mini","messages":[{"role":"system","content":"be brief"},{"role":"user","content":"hello"}],"max_tokens":16}' \
    "$GW/v1/chat/completions")
  if grep -qi '^x-llmgw-cache: exact-hit' "$hdrs"; then break; fi
  sleep 0.2
done
echo "cache status: $status $(grep -i '^x-llmgw' "$hdrs" | tr -d '\r' | tr '\n' ' ')"
[ "$status" = "200" ] || { echo "FAIL: cache hit expected 200"; exit 1; }
grep -qi '^x-llmgw-cache: exact-hit' "$hdrs" || { echo "FAIL: expected an exact cache hit"; exit 1; }
grep -qi '^x-llmgw-provider: cache' "$hdrs" || { echo "FAIL: hit should report provider cache"; exit 1; }
grep -qi '^x-llmgw-attempts: 0' "$hdrs" || { echo "FAIL: hit should report 0 attempts"; exit 1; }
grep -q '"finish_reason":"stop"' "$body" || { echo "FAIL: cached finish_reason"; exit 1; }
hit_id=$(grep -o '"id":"[^"]*"' "$body" | head -1)
[ -n "$hit_id" ] && [ "$hit_id" != "$first_id" ] || { echo "FAIL: cached response must carry a fresh id ($first_id vs $hit_id)"; exit 1; }
# Streaming request for the same prompt is served from the same entry.
: > "$body"
status=$(curl -sS -N -o "$body" -D "$hdrs" -w '%{http_code}' -H 'Content-Type: application/json' -H "$AUTH" \
  -H 'X-Request-ID: smoke-cache-stream' \
  -d '{"model":"gpt-4o-mini","stream":true,"messages":[{"role":"system","content":"be brief"},{"role":"user","content":"hello"}],"max_tokens":16}' \
  "$GW/v1/chat/completions")
[ "$status" = "200" ] || { echo "FAIL: cached stream expected 200"; exit 1; }
grep -qi '^x-llmgw-cache: exact-hit' "$hdrs" || { echo "FAIL: stream should be a cache hit"; exit 1; }
grep -q '"role":"assistant"' "$body" && grep -q '"finish_reason":"stop"' "$body" && tail -c 20 "$body" | grep -q '\[DONE\]' \
  || { echo "FAIL: synthesized stream shape: $(head -c 400 "$body")"; exit 1; }
# Bypass header is honored.
status=$(curl -sS -o "$body" -D "$hdrs" -w '%{http_code}' -H 'Content-Type: application/json' -H "$AUTH" -H 'x-llmgw-cache: bypass' \
  -d '{"model":"gpt-4o-mini","messages":[{"role":"system","content":"be brief"},{"role":"user","content":"hello"}],"max_tokens":16}' "$GW/v1/chat/completions")
grep -qi '^x-llmgw-cache: bypass' "$hdrs" || { echo "FAIL: x-llmgw-cache: bypass not honored"; exit 1; }
# Semantic tier: the mock's @group/@dist tags place the second prompt at
# cosine 0.97 from the first, above the 0.95 threshold, so it hits without
# an exact match; a distant paraphrase misses.
status=$(curl -sS -o "$body" -D "$hdrs" -w '%{http_code}' -H 'Content-Type: application/json' -H "$AUTH" -H 'X-Request-ID: smoke-sem-miss' \
  -d '{"model":"gpt-4o-mini","messages":[{"role":"user","content":"@group=smoke what is 2+2"}],"max_tokens":16}' "$GW/v1/chat/completions")
[ "$status" = "200" ] && grep -qi '^x-llmgw-cache: miss' "$hdrs" || { echo "FAIL: semantic priming request: $status $(grep -i x-llmgw-cache "$hdrs")"; exit 1; }
for _ in $(seq 1 20); do
  status=$(curl -sS -o "$body" -D "$hdrs" -w '%{http_code}' -H 'Content-Type: application/json' -H "$AUTH" -H 'X-Request-ID: smoke-sem-hit' \
    -d '{"model":"gpt-4o-mini","messages":[{"role":"user","content":"@group=smoke @dist=0.03 what is two plus two"}],"max_tokens":16}' "$GW/v1/chat/completions")
  if grep -qi '^x-llmgw-cache: semantic-hit' "$hdrs"; then break; fi
  sleep 0.2
done
echo "semantic status: $status $(grep -iE '^x-llmgw-(cache|cache-similarity|provider)' "$hdrs" | tr -d '\r' | tr '\n' ' ')"
grep -qi '^x-llmgw-cache: semantic-hit' "$hdrs" || { echo "FAIL: expected a semantic hit"; exit 1; }
grep -qi '^x-llmgw-cache-similarity: 0.97' "$hdrs" || { echo "FAIL: expected similarity 0.97xx"; exit 1; }
status=$(curl -sS -o "$body" -D "$hdrs" -w '%{http_code}' -H 'Content-Type: application/json' -H "$AUTH" \
  -d '{"model":"gpt-4o-mini","messages":[{"role":"user","content":"@group=smoke @dist=0.2 something else entirely"}],"max_tokens":16}' "$GW/v1/chat/completions")
grep -qi '^x-llmgw-cache: miss' "$hdrs" || { echo "FAIL: distant prompt should miss"; exit 1; }
rows=$($COMPOSE exec -T postgres psql -U llmgw -d llmgw -tAc \
  "SELECT count(*) FROM usage_events WHERE request_id='smoke-sem-hit' AND status='cache_hit' AND cache_result='semantic-hit' AND cache_similarity > 0.95 AND embedding_tokens > 0 AND embedding_cost_nanousd > 0 AND saved_cost_nanousd > 0")
[ "$rows" = "1" ] || { echo "FAIL: expected a semantic-hit usage row with embedding cost, got '$rows'"; exit 1; }
rows=$($COMPOSE exec -T postgres psql -U llmgw -d llmgw -tAc \
  "SELECT count(*) FROM cache_entries WHERE embedding IS NOT NULL AND embedding_model='text-embedding-3-small'")
[ "$rows" -ge 1 ] || { echo "FAIL: expected stored embeddings, got '$rows'"; exit 1; }
# expvar lives on the admin listener, not the public one.
ADMIN="${ADMIN:-http://127.0.0.1:6060}"
curl -fsS "$ADMIN/debug/vars" > "$body"
grep -q '"llmgw_cache"' "$body" && grep -q '"exact_hits": [1-9]' "$body" && grep -q '"semantic_hits": [1-9]' "$body" || { echo "FAIL: /debug/vars lacks cache counters: $(head -c 300 "$body")"; exit 1; }
status=$(curl -sS -o /dev/null -w '%{http_code}' "$GW/debug/vars")
[ "$status" = "404" ] || { echo "FAIL: /debug/vars must not be served on the public listener (got $status)"; exit 1; }
rows=$($COMPOSE exec -T postgres psql -U llmgw -d llmgw -tAc \
  "SELECT count(*) FROM usage_events WHERE request_id='smoke-cache-hit' AND status='cache_hit' AND cache_result='exact-hit' AND provider='cache' AND prompt_tokens=0 AND completion_tokens=0 AND cost_nanousd=0 AND saved_cost_nanousd>0 AND attempts=0")
[ "$rows" = "1" ] || { echo "FAIL: expected a cache_hit usage row with saved cost, got '$rows'"; exit 1; }
rows=$($COMPOSE exec -T postgres psql -U llmgw -d llmgw -tAc \
  "SELECT count(*) FROM usage_events WHERE request_id='smoke-1' AND cache_result='miss' AND cost_nanousd>0")
[ "$rows" = "1" ] || { echo "FAIL: expected the miss row to carry a cost, got '$rows'"; exit 1; }

# --- second chain: the Anthropic primary serves claude-sonnet-5 ---
status=$(curl -sS -o "$body" -D "$hdrs" -w '%{http_code}' -H 'Content-Type: application/json' -H "$AUTH" \
  -H 'X-Request-ID: smoke-3' \
  -d '{"model":"claude-sonnet-5","messages":[{"role":"user","content":"hello"}],"max_tokens":16}' "$GW/v1/chat/completions")
[ "$status" = "200" ] || { echo "FAIL: claude-sonnet-5 expected 200: $status $(cat "$body")"; exit 1; }
grep -qi '^x-llmgw-provider: anthropic-mock' "$hdrs" || { echo "FAIL: claude-sonnet-5 should be served by anthropic-mock"; exit 1; }
grep -q '"model":"claude-sonnet-5"' "$body" || { echo "FAIL: response model for claude-sonnet-5"; exit 1; }

status=$(curl -sS -o "$body" -w '%{http_code}' -H 'Content-Type: application/json' -H "$AUTH" \
  -d '{"model":"nope","messages":[{"role":"user","content":"x"}]}' "$GW/v1/chat/completions")
[ "$status" = "404" ] && grep -q '"type":"not_found_error"' "$body" || { echo "FAIL: unknown model should be 404: $status $(cat "$body")"; exit 1; }

# --- streaming: -N disables curl's buffering so we see chunks as they arrive ---
: > "$body"
status=$(curl -sS -N -o "$body" -D "$hdrs" -w '%{http_code}' \
  -H 'Content-Type: application/json' -H "$AUTH" -H 'X-Request-ID: smoke-2' \
  -d '{"model":"gpt-4o-mini","stream":true,"stream_options":{"include_usage":true},"messages":[{"role":"user","content":"hello"}],"max_tokens":16}' \
  "$GW/v1/chat/completions")
echo "stream status: $status"
head -c 600 "$body"; echo
[ "$status" = "200" ] || { echo "FAIL: stream expected 200"; exit 1; }
grep -qi '^content-type: text/event-stream' "$hdrs" || { echo "FAIL: stream content-type"; exit 1; }
grep -q '"object":"chat.completion.chunk"' "$body" || { echo "FAIL: no chunks"; exit 1; }
grep -q '"role":"assistant"' "$body" || { echo "FAIL: no role chunk"; exit 1; }
grep -q '"finish_reason":"stop"' "$body" || { echo "FAIL: no finish_reason"; exit 1; }
grep -q '"total_tokens":' "$body" || { echo "FAIL: no usage chunk"; exit 1; }
tail -c 20 "$body" | grep -q '\[DONE\]' || { echo "FAIL: no [DONE] at end"; exit 1; }
grep -qi '^x-llmgw-provider: openai-mock' "$hdrs" || { echo "FAIL: stream should be served by openai-mock"; exit 1; }

# --- rate limiting: a key with rpm=2 gets a 429 on the third request ---
LKEY=$($COMPOSE exec -T gateway /app keys create --name smoke-limited --rpm 2 2>/dev/null)
[[ "$LKEY" == llmgw_* ]] || { echo "FAIL: limited key creation returned '$LKEY'"; exit 1; }
codes=""
for i in 1 2 3; do
  status=$(curl -sS -o "$body" -D "$hdrs" -w '%{http_code}' -H 'Content-Type: application/json' \
    -H "Authorization: Bearer $LKEY" -H "X-Request-ID: smoke-rl-$i" \
    -d '{"model":"gpt-4o-mini","messages":[{"role":"user","content":"x"}],"max_tokens":8}' "$GW/v1/chat/completions")
  codes="$codes$status "
done
echo "rate limit statuses: $codes"
[ "$codes" = "200 200 429 " ] || { echo "FAIL: expected 200 200 429"; exit 1; }
grep -qi '^retry-after: [0-9]' "$hdrs" || { echo "FAIL: 429 lacks Retry-After"; exit 1; }
grep -qi '^x-ratelimit-limit-requests: 2' "$hdrs" || { echo "FAIL: x-ratelimit-limit-requests"; exit 1; }
grep -qi '^x-ratelimit-remaining-requests: 0' "$hdrs" || { echo "FAIL: x-ratelimit-remaining-requests"; exit 1; }
grep -q '"type":"rate_limit_error"' "$body" || { echo "FAIL: 429 body not rate_limit_error: $(cat "$body")"; exit 1; }
rows=$($COMPOSE exec -T postgres psql -U llmgw -d llmgw -tAc \
  "SELECT count(*) FROM usage_events WHERE request_id='smoke-rl-3' AND status='rate_limited' AND prompt_tokens=0 AND completion_tokens=0")
[ "$rows" = "1" ] || { echo "FAIL: expected a rate_limited usage row, got '$rows'"; exit 1; }

# --- failover: script the primary (openai-mock) to 503 twice for gpt-4o-mini;
# the gateway retries once, then the cross-model Anthropic fallback serves ---
curl -fsS -X POST "$MOCK/mock/scripts" -H 'Content-Type: application/json' \
  -d '{"model":"gpt-4o-mini","steps":[{"X-Mock-Status":"503"},{"X-Mock-Status":"503"}]}' >/dev/null
status=$(curl -sS -o "$body" -D "$hdrs" -w '%{http_code}' -H 'Content-Type: application/json' -H "$AUTH" \
  -H 'X-Request-ID: smoke-failover' \
  -d '{"model":"gpt-4o-mini","messages":[{"role":"user","content":"hello"}],"max_tokens":8}' "$GW/v1/chat/completions")
echo "failover status: $status $(grep -i '^x-llmgw' "$hdrs" | tr -d '\r' | tr '\n' ' ')"
[ "$status" = "200" ] || { echo "FAIL: failover expected 200: $(cat "$body")"; exit 1; }
grep -qi '^x-llmgw-attempts: 3' "$hdrs" || { echo "FAIL: expected 3 attempts"; exit 1; }
grep -qi '^x-llmgw-provider: anthropic-mock' "$hdrs" || { echo "FAIL: expected anthropic-mock to serve"; exit 1; }
grep -q '"model":"claude-haiku-4-5-20251001"' "$body" || { echo "FAIL: cross-model response must report the serving model: $(cat "$body")"; exit 1; }
rows=$($COMPOSE exec -T postgres psql -U llmgw -d llmgw -tAc \
  "SELECT count(*) FROM usage_events WHERE request_id='smoke-failover' AND status='completed' AND provider='anthropic-mock' AND attempts=3 AND jsonb_array_length(attempt_log)=3 AND attempt_log->0->>'outcome'='status_503'")
[ "$rows" = "1" ] || { echo "FAIL: expected a 3-attempt usage row, got '$rows'"; exit 1; }

# --- circuit breaker: 503 the primary until it opens (threshold 5, two
# attempts per request → three requests), then a request skips it: one
# attempt, served by the fallback, primary not called ---
curl -fsS -X POST "$MOCK/mock/scripts" -H 'Content-Type: application/json' \
  -d '{"model":"gpt-4o-mini","steps":[{"X-Mock-Status":"503"},{"X-Mock-Status":"503"},{"X-Mock-Status":"503"},{"X-Mock-Status":"503"},{"X-Mock-Status":"503"},{"X-Mock-Status":"503"}]}' >/dev/null
for i in 1 2 3; do
  curl -sS -o /dev/null -H 'Content-Type: application/json' -H "$AUTH" -H "X-Request-ID: smoke-br-$i" \
    -d '{"model":"gpt-4o-mini","messages":[{"role":"user","content":"x"}],"max_tokens":8}' "$GW/v1/chat/completions"
done
before=$(curl -fsS "$MOCK/mock/calls?model=gpt-4o-mini")
status=$(curl -sS -o "$body" -D "$hdrs" -w '%{http_code}' -H 'Content-Type: application/json' -H "$AUTH" \
  -H 'X-Request-ID: smoke-breaker' \
  -d '{"model":"gpt-4o-mini","messages":[{"role":"user","content":"x"}],"max_tokens":8}' "$GW/v1/chat/completions")
after=$(curl -fsS "$MOCK/mock/calls?model=gpt-4o-mini")
echo "breaker status: $status $(grep -i '^x-llmgw' "$hdrs" | tr -d '\r' | tr '\n' ' ') primary calls before/after: $before $after"
[ "$status" = "200" ] || { echo "FAIL: breaker expected 200: $(cat "$body")"; exit 1; }
grep -qi '^x-llmgw-attempts: 1' "$hdrs" || { echo "FAIL: expected 1 attempt with the primary open"; exit 1; }
grep -qi '^x-llmgw-provider: anthropic-mock' "$hdrs" || { echo "FAIL: expected the fallback to serve"; exit 1; }
[ "$before" = "$after" ] || { echo "FAIL: open primary was called"; exit 1; }
# grep without -q: with pipefail, -q exiting on the first match would
# SIGPIPE compose logs and fail the pipeline.
$COMPOSE logs gateway 2>/dev/null | grep '"msg":"circuit breaker state change".*"to":"open"' >/dev/null || { echo "FAIL: no breaker-open log line"; exit 1; }

# --- usage rows persisted (recorded after the response; allow a moment) ---
sleep 1
rows=$($COMPOSE exec -T postgres psql -U llmgw -d llmgw -tAc \
  "SELECT count(*) FROM usage_events WHERE request_id IN ('smoke-1','smoke-2') AND status='completed' AND usage_source='provider' AND provider='openai-mock' AND upstream_model='gpt-4o-mini'")
[ "$rows" = "2" ] || { echo "FAIL: expected 2 completed openai-mock usage rows, got '$rows'"; exit 1; }
rows=$($COMPOSE exec -T postgres psql -U llmgw -d llmgw -tAc \
  "SELECT count(*) FROM usage_events WHERE request_id='smoke-3' AND status='completed' AND provider='anthropic-mock' AND upstream_model='claude-sonnet-5'")
[ "$rows" = "1" ] || { echo "FAIL: expected 1 anthropic-mock usage row, got '$rows'"; exit 1; }
$COMPOSE exec -T postgres psql -U llmgw -d llmgw -c \
  "SELECT request_id, provider, upstream_model, attempts, stream, status, prompt_tokens, completion_tokens, usage_source, latency_ms, ttft_ms FROM usage_events WHERE request_id LIKE 'smoke-%' ORDER BY id"

echo "SMOKE OK"

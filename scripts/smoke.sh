#!/usr/bin/env bash
# One real request through the composed stack. Exits non-zero on any
# deviation from the OpenAI response shape.
set -euo pipefail

GW="${GW:-http://localhost:8080}"

for _ in $(seq 1 30); do
  if curl -fsS "$GW/healthz" >/dev/null 2>&1; then break; fi
  sleep 1
done
curl -fsS "$GW/healthz" >/dev/null || { echo "gateway not healthy at $GW"; exit 1; }

hdrs=$(mktemp); body=$(mktemp); trap 'rm -f "$hdrs" "$body"' EXIT
status=$(curl -sS -o "$body" -D "$hdrs" -w '%{http_code}' \
  -H 'Content-Type: application/json' \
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

status=$(curl -sS -o "$body" -w '%{http_code}' -H 'Content-Type: application/json' \
  -d '{"model":"nope","messages":[{"role":"user","content":"x"}]}' "$GW/v1/chat/completions")
[ "$status" = "404" ] && grep -q '"type":"not_found_error"' "$body" || { echo "FAIL: unknown model should be 404: $status $(cat "$body")"; exit 1; }

# Streaming: -N disables curl's buffering so we see chunks as they arrive.
: > "$body"
status=$(curl -sS -N -o "$body" -D "$hdrs" -w '%{http_code}' \
  -H 'Content-Type: application/json' \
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

echo "SMOKE OK"

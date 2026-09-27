#!/usr/bin/env bash
# Phase 7 benchmark driver: brings up the pinned bench stack, runs every
# scenario, merges the gateway's own timings, captures a CPU profile and
# renders results/RESULTS.md. Everything the README quotes comes from the
# files this writes.
#
#   ./scripts/bench.sh            full run (3 reps x 60s per scenario)
#   ./scripts/bench.sh --smoke    3s per scenario, one rep: shape check only
#   ./scripts/bench.sh --down     stop the bench stack
#
# The generator runs on the host, pinned away from the containers; see
# "CPU topology" below.
set -euo pipefail
cd "$(dirname "$0")/.."

SMOKE=0
for arg in "$@"; do
  case "$arg" in
    --smoke) SMOKE=1 ;;
    --down) docker compose -f docker-compose.yml -f docker-compose.bench.yml down -v; exit 0 ;;
    *) echo "unknown flag $arg" >&2; exit 2 ;;
  esac
done

DURATION=60s; WARMUP=10s; REPS=3; SWEEP_STEPS="4 8 16 32 64 128"
if [ "$SMOKE" = "1" ]; then DURATION=3s; WARMUP=1s; REPS=1; SWEEP_STEPS="4 16"; fi

GW=http://localhost:8080
MOCK=http://localhost:9090
ADMIN=http://127.0.0.1:6060
RESULTS=results
LOGS=$RESULTS/logs
mkdir -p "$RESULTS" "$LOGS"

# --- CPU topology -----------------------------------------------------------
# This box is hybrid (P-cores with SMT siblings, E-cores without), so pinning
# by CPU number alone would put the gateway on P-cores in one run and E-cores
# in the next, an effect far larger than anything being measured. Cores are
# therefore allocated whole (all siblings of a physical core together), and
# the resolved assignment is recorded in every results file.
cpu_list() { # $1: list of physical core ids -> comma-separated logical cpus
  local want=" $1 " out=()
  for d in /sys/devices/system/cpu/cpu[0-9]*; do
    local cpu=${d##*/cpu} core
    core=$(cat "$d/topology/core_id" 2>/dev/null || echo "")
    [ -n "$core" ] || continue
    [[ "$want" == *" $core "* ]] && out+=("$cpu")
  done
  (IFS=,; echo "${out[*]}")
}

mapfile -t CORES < <(for d in /sys/devices/system/cpu/cpu[0-9]*; do
  cat "$d/topology/core_id" 2>/dev/null; done | sort -n -u)
if [ "${#CORES[@]}" -lt 6 ]; then
  echo "bench: need at least 6 physical cores to separate gateway, mock, postgres and generator; found ${#CORES[@]}" >&2
  exit 1
fi
GATEWAY_CPUS=$(cpu_list "${CORES[0]} ${CORES[1]}")
MOCK_CPUS=$(cpu_list "${CORES[2]} ${CORES[3]}")
POSTGRES_CPUS=$(cpu_list "${CORES[4]}")
LOADGEN_CPUS=$(cpu_list "$(printf '%s ' "${CORES[@]:5}")")
export GATEWAY_CPUS MOCK_CPUS POSTGRES_CPUS
export GATEWAY_GOMAXPROCS=$(($(tr -cd , <<<"$GATEWAY_CPUS" | wc -c) + 1))
export MOCK_GOMAXPROCS=$(($(tr -cd , <<<"$MOCK_CPUS" | wc -c) + 1))
echo "bench: gateway=$GATEWAY_CPUS mock=$MOCK_CPUS postgres=$POSTGRES_CPUS loadgen=$LOADGEN_CPUS"

# Repeated -label flags: a cpuset contains commas, so one comma-separated
# string would not survive parsing.
LABELS=(-label "gateway_cpus=$GATEWAY_CPUS" -label "mock_cpus=$MOCK_CPUS"
        -label "postgres_cpus=$POSTGRES_CPUS" -label "loadgen_cpus=$LOADGEN_CPUS"
        -label "gateway_gomaxprocs=$GATEWAY_GOMAXPROCS")

COMPOSE="docker compose -f docker-compose.yml -f docker-compose.bench.yml"

# --- stack ------------------------------------------------------------------
$COMPOSE up --build -d --wait
go build -o "$RESULTS/loadgen.bin" ./cmd/loadgen

# Breaker and limiter state is in-memory; a gateway left from an earlier run
# would start these scenarios with a warm (or open) state.
$COMPOSE restart gateway >/dev/null
for _ in $(seq 1 30); do curl -fsS "$GW/healthz" >/dev/null 2>&1 && break; sleep 1; done
curl -fsS "$GW/healthz" >/dev/null || { echo "bench: gateway not healthy" >&2; exit 1; }

# One key per bucket for the many-keys scenario; the rest reuse the first.
# A wiped database (docker compose down -v) takes api_keys with it, so a
# stale key file would 401 every request.
KEYFILE=$RESULTS/.keys
if [ -s "$KEYFILE" ] && ! curl -fsS -o /dev/null -X POST "$GW/v1/chat/completions" \
     -H "Authorization: Bearer $(head -1 "$KEYFILE")" -H 'Content-Type: application/json' \
     -d '{"model":"bench-nocache","messages":[{"role":"user","content":"x"}],"max_tokens":1}'; then
  echo "bench: stored keys no longer work (database wiped?), minting new ones"
  : > "$KEYFILE"
fi
if [ ! -s "$KEYFILE" ]; then
  : > "$KEYFILE"
  for i in $(seq 1 16); do
    $COMPOSE exec -T gateway /app keys create --name "bench-$i" 2>/dev/null >> "$KEYFILE"
  done
fi
KEYS=$(wc -l < "$KEYFILE")
echo "bench: $KEYS api keys"

# taskset pins the generator to the cores no container is using. Without it
# the generator and the gateway share cores and the measurement includes the
# generator's own scheduling delay.
# cache_rows is how many entries the semantic index already holds. It is
# recorded with every scenario because it is not a constant: each cache
# scenario leaves thousands of vectors behind, the next one's HNSW scans are
# slower for it, and a latency measured without it is not reproducible. An
# earlier run of this script reported the semantic tier serving 100% of
# requests at 50/s in 27ms, and the identical scenario at 374ms an hour
# later, purely because the table had grown.
cache_rows() {
  $COMPOSE exec -T postgres psql -U llmgw -d llmgw -tAc \
    "SELECT count(*) FROM cache_entries" 2>/dev/null | tr -d ' \r' || echo "unknown"
}

run_scenario() { # $1 scenario, $2 file suffix (may be empty), rest: extra flags
  local name=$1 suffix=$2; shift 2
  local tag="$name$suffix"
  local rows; rows=$(cache_rows)
  local started; started=$(date -u +%Y-%m-%dT%H:%M:%SZ)
  taskset -c "$LOADGEN_CPUS" "$RESULTS/loadgen.bin" run \
    -scenario "$name" -suffix "$suffix" -gateway "$GW" -mock "$MOCK" -keys-file "$KEYFILE" \
    -duration "$DURATION" -warmup "$WARMUP" -reps "$REPS" -out "$RESULTS" \
    -label "cache_rows_before=$rows" "${LABELS[@]}" "$@"
  # The gateway's own bench lines for the window that just ran. --since is
  # coarse (whole seconds); loadgen analyze filters precisely, by each
  # repetition's recorded measurement window.
  $COMPOSE logs --no-log-prefix --since "$started" gateway > "$LOGS/$tag.log" 2>/dev/null || true
  if grep -q '"msg":"bench"' "$LOGS/$tag.log"; then
    "$RESULTS/loadgen.bin" analyze -result "$RESULTS/$tag.json" -log "$LOGS/$tag.log"
  fi
  echo "bench: $tag done (cache_entries before: $rows, after: $(cache_rows))"
}

# --- scenarios --------------------------------------------------------------
# SCENARIOS, SEMANTIC_RATES, SKIP_SWEEP, SKIP_PROFILE and SKIP_MICRO exist so a
# single scenario can be re-run after a change without repeating 90 minutes of
# work, and so that partial re-runs are as reproducible as the full one.
SCENARIOS="${SCENARIOS:-direct-json gw-json direct-stream gw-stream \
  limiter-1key limiter-manykeys \
  cache-miss cache-exact-hit cache-semantic-hit \
  failover-503 hitrate-zipf}"
for s in $SCENARIOS; do
  run_scenario "$s" ""
done

# The semantic tier's ceiling is a database question: each lookup is an HNSW
# scan under cache.lookup_timeout, and past some rate the timeout fires and
# the cache bypasses instead of answering. Sweeping the arrival rate is what
# locates that point; a single rate only says "it worked" or "it didn't".
# SEMANTIC_SUFFIX distinguishes two sweeps of the same rates at different
# index sizes: the tier's latency depends on how many vectors the key's
# entries table already holds, so rate alone does not identify a measurement.
for r in ${SEMANTIC_RATES:-25 50 100}; do
  run_scenario cache-semantic-hit "-r$r${SEMANTIC_SUFFIX:-}" -rate "$r"
done

# Throughput sweep: rising worker counts until p99 degrades or errors appear.
# The direct sweep is what proves a gateway ceiling is the gateway's.
if [ "${SKIP_SWEEP:-0}" != "1" ]; then
for w in $SWEEP_STEPS; do
  run_scenario sweep-gw "-w$w" -workers "$w"
  run_scenario sweep-direct "-w$w" -workers "$w"
done
fi

# --- CPU profile under load -------------------------------------------------
# Taken while a scenario is actually running, on the admin listener, which is
# bound to loopback and never on the public port.
if [ "${SKIP_PROFILE:-0}" != "1" ]; then
echo "bench: capturing a CPU profile under load"
taskset -c "$LOADGEN_CPUS" "$RESULTS/loadgen.bin" run \
  -scenario gw-json -gateway "$GW" -mock "$MOCK" -keys-file "$KEYFILE" \
  -duration 40s -warmup 5s -reps 1 -out "$RESULTS" -suffix "-profile" "${LABELS[@]}" &
LOADPID=$!
sleep 10
curl -fsS "$ADMIN/debug/pprof/profile?seconds=30" -o "$RESULTS/cpu.pprof" || echo "bench: profile capture failed" >&2
wait $LOADPID || true
if [ -s "$RESULTS/cpu.pprof" ]; then
  go tool pprof -top -nodecount=25 "$RESULTS/cpu.pprof" > "$RESULTS/cpu-top.txt" 2>/dev/null || true
fi
fi

# --- microbenchmarks --------------------------------------------------------
# Raw output is committed; bench.sh reports the median of the iterations.
# benchstat is deliberately not used: it is a tool dependency whose only
# no-go.mod invocation (`go run ...@latest`) needs the network at benchmark
# time, in a phase whose point is that the numbers come from what is
# committed here.
if [ "${SKIP_MICRO:-0}" != "1" ]; then
echo "bench: microbenchmarks"
taskset -c "$LOADGEN_CPUS" go test -run '^$' -bench . -benchmem -count=10 \
  ./internal/ratelimit/ ./internal/sse/ ./internal/breaker/ ./internal/provider/anthropic/ \
  > "$RESULTS/micro.txt" 2>&1 || echo "bench: microbenchmarks failed, see $RESULTS/micro.txt" >&2
# Median ns/op across the 10 iterations of each benchmark, from the raw file.
awk '
  /^Benchmark/ { name=$1; sub(/-[0-9]+$/, "", name); vals[name] = vals[name] " " $3 }
  END {
    for (k in vals) {
      n = split(vals[k], v, " ")
      for (i = 1; i < n; i++) for (j = i+1; j <= n; j++) if (v[j]+0 < v[i]+0) { t=v[i]; v[i]=v[j]; v[j]=t }
      printf "%-45s median %10.1f ns/op   min %s   max %s   (n=%d)\n", k, v[int((n+1)/2)]+0, v[1], v[n], n
    }
  }' "$RESULTS/micro.txt" | sort > "$RESULTS/micro-summary.txt" || true
fi

# --- render -----------------------------------------------------------------
"$RESULTS/loadgen.bin" render -dir "$RESULTS" -out "$RESULTS/RESULTS.md"
rm -f "$RESULTS/loadgen.bin"
echo "bench: wrote $RESULTS/RESULTS.md"

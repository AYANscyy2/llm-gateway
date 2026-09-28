#!/usr/bin/env bash
# Runs the integration test suite (//go:build integration) against the
# compose postgres. Starts only the postgres service; leaves it running
# unless STOP=1.
set -euo pipefail
cd "$(dirname "$0")/.."

# CI supplies its own database as a service container and sets
# LLMGW_TEST_DATABASE_URL; only start compose when nobody has. This keeps
# one definition of "run the integration suite" for CI and for a laptop.
started_compose=0
if [ -z "${LLMGW_TEST_DATABASE_URL:-}" ]; then
  docker compose up -d --wait postgres
  started_compose=1
  export LLMGW_TEST_DATABASE_URL="postgres://llmgw:llmgw@localhost:${PGPORT:-5433}/llmgw?sslmode=disable"
fi

# -p 1: packages share one database and the store tests reset its schema,
# so package-level parallelism would race. gotest.sh turns a skipped test
# into a failure: these tests must fail loudly without a database.
rc=0
./scripts/gotest.sh -race -count=1 -p 1 -tags=integration ./... || rc=$?

if [ "${STOP:-0}" = "1" ] && [ "$started_compose" = "1" ]; then docker compose stop postgres; fi
exit $rc

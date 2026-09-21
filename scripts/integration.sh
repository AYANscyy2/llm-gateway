#!/usr/bin/env bash
# Runs the integration test suite (//go:build integration) against the
# compose postgres. Starts only the postgres service; leaves it running
# unless STOP=1.
set -euo pipefail
cd "$(dirname "$0")/.."

docker compose up -d --wait postgres
export LLMGW_TEST_DATABASE_URL="postgres://llmgw:llmgw@localhost:${PGPORT:-5433}/llmgw?sslmode=disable"

# -p 1: packages share one database and the store tests reset its schema,
# so package-level parallelism would race.
go test -race -count=1 -p 1 -tags=integration ./...
rc=$?

if [ "${STOP:-0}" = "1" ]; then docker compose stop postgres; fi
exit $rc

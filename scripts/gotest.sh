#!/usr/bin/env bash
# Runs `go test` in JSON mode, reproduces the normal human-readable output,
# and fails if any test skipped.
#
# Why this exists: tests that need Postgres must fail when the database is
# missing, never skip (CLAUDE.md). A skip is invisible in a green CI run,
# so it is turned into a failure here instead of being trusted.
#
# Usage: scripts/gotest.sh [go test args...]
set -euo pipefail
cd "$(dirname "$0")/.."

events=$(mktemp); trap 'rm -f "$events"' EXIT

rc=0
# pipefail propagates go test's exit status through tee/jq.
go test -json "$@" | tee "$events" | jq -j 'if .Action == "output" then .Output else empty end' || rc=$?

# A package with no test files also reports Action=="skip", with no .Test
# field; only a skipped test function is a problem.
skipped=$(jq -r 'select(.Action == "skip" and .Test != null) | "\(.Package) \(.Test)"' "$events" | sort -u)
if [ -n "$skipped" ]; then
  echo
  echo "FAIL: tests skipped (skips are not allowed; see CLAUDE.md):"
  echo "$skipped" | sed 's/^/  /'
  exit 1
fi
exit $rc

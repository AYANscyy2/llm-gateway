.PHONY: verify lint unit fuzz integration smoke bench bench-smoke

verify: lint unit integration smoke

# Pinned here and in .github/workflows/ci.yml; keep the two in step.
GOLANGCI_LINT_VERSION := v2.6.1

lint:
	gofmt -l . | tee /dev/stderr | test -z "$$(cat)"
	go vet ./...
	@test -x bin/golangci-lint || GOBIN=$$PWD/bin go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@$(GOLANGCI_LINT_VERSION)
	./bin/golangci-lint run --timeout=5m ./...

unit:
	./scripts/gotest.sh -race -count=1 ./...

# The same 30s per target CI runs. A crasher lands in the package's
# testdata/fuzz and is committed as a regression case.
fuzz:
	go test -count=1 -run='^$$' -fuzz='^FuzzReaderNext$$' -fuzztime=30s ./internal/sse/
	go test -count=1 -run='^$$' -fuzz='^FuzzWriteRead$$' -fuzztime=30s ./internal/sse/
	go test -count=1 -run='^$$' -fuzz='^FuzzDecodeChatRequest$$' -fuzztime=30s ./internal/openai/

integration:
	./scripts/integration.sh

smoke:
	docker compose up --build -d --wait
	./scripts/smoke.sh

# Benchmarks (Phase 7). bench-smoke runs every scenario for 3s to check the
# harness end to end; bench does the real 3x60s runs and writes results/.
bench:
	./scripts/bench.sh

bench-smoke:
	./scripts/bench.sh --smoke

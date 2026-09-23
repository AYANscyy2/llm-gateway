.PHONY: verify unit integration smoke bench bench-smoke

verify: unit integration smoke

unit:
	gofmt -l . | tee /dev/stderr | test -z "$$(cat)"
	go vet ./...
	go test -race -count=1 ./...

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

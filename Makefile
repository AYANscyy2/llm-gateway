.PHONY: verify unit integration smoke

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

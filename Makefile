.PHONY: build run fmt lint test check docker-build docker-test tools deploy

build:
	CGO_ENABLED=0 go build -o code-execution-sandbox ./cmd/code-execution-sandbox

run: build
	./code-execution-sandbox

fmt:
	gofmt -w .
	goimports -w .

lint:
	golangci-lint run ./...

test:
	go test ./... -race

check: fmt lint test

docker-build:
	docker compose build sandbox

# Runs the full suite including the Docker-gated sandbox/integration tests
# (internal/sandbox, test/integration) — these skip automatically if
# docker-build hasn't been run yet.
docker-test: docker-build test

tools:
	go install golang.org/x/tools/cmd/goimports@latest
	go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@latest

deploy:
	./scripts/deploy.sh

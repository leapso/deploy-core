# deploy-core: development commands.
GO       ?= go
VERSION  ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo 0.1.0-dev)
UPDATE_KEY ?= # ed25519 public key (hex) that signs updates
LDFLAGS  := -s -w -X main.version=$(VERSION) -X main.updateKey=$(strip $(UPDATE_KEY))
BIN      := bin/deploy-core
DATA_DIR ?= ./data

.PHONY: build run test docs test-integration contract vet fmt build-linux build-linux-amd64 build-linux-arm64 clean

build: ## Binary for the current machine
	CGO_ENABLED=0 $(GO) build -trimpath -ldflags "$(LDFLAGS)" -o $(BIN) ./cmd/deploy-core

run: build ## Runs Deploy locally (data in ./data)
	$(BIN) --data-dir $(DATA_DIR) --log-level debug

test: ## Unit tests and API contract (no Docker)
	$(GO) test ./...

docs: ## Refreshes the route list of API.md from api/openapi.yaml
	$(GO) test ./internal/api -run TestDoc -update -count=1

contract: ## Checks the version of the contract against the last published one
	./scripts/contract.sh

test-integration: ## Exercises every route on an isolated Docker (KEEP=1 to keep it)
	./scripts/integration.sh

vet:
	$(GO) vet ./...
	$(GO) vet -tags integration ./...

fmt:
	gofmt -w cmd internal api

build-linux: build-linux-amd64 build-linux-arm64 ## Static Linux binaries

build-linux-amd64:
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 $(GO) build -trimpath -ldflags "$(LDFLAGS)" -o bin/deploy-core-linux-amd64 ./cmd/deploy-core

build-linux-arm64:
	CGO_ENABLED=0 GOOS=linux GOARCH=arm64 $(GO) build -trimpath -ldflags "$(LDFLAGS)" -o bin/deploy-core-linux-arm64 ./cmd/deploy-core

clean:
	rm -rf bin dist

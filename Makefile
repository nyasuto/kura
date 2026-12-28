.DEFAULT_GOAL := help

help: ## Show the targets
	@grep -E '^[a-z-]+:.*## ' $(MAKEFILE_LIST) | awk -F ':.*## ' '{printf "  %-10s %s\n", $$1, $$2}'

build: ## Build bin/kura
	go build -o bin/kura ./cmd/kura

fmt: ## Format the code
	golangci-lint fmt ./...

fmt-check: ## Fail if the code is not formatted
	golangci-lint fmt --diff ./...

lint: ## Run the linters (golangci-lint 2.x)
	golangci-lint run ./...

test: ## Run all tests with the race detector
	go test -race ./...

pr-ready: fmt-check lint build test ## Everything CI requires; run before a PR

.PHONY: help build fmt fmt-check lint test pr-ready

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

# Not cached: Go does not know that the tests in e2e depend on the whole program
test: ## Run all tests with the race detector
	go test -race -count=1 ./...

soak: ## Kill the server 1000 times under load (about 5 minutes; KILLS=n for another number)
	go test ./e2e -run Survive -count=1 -v -timeout 2h -kills $(or $(KILLS),1000)

vulncheck: ## Look for known vulnerabilities
	go run golang.org/x/vuln/cmd/govulncheck@v1.11.0 ./...

pr-ready: fmt-check lint build test ## The Quality job of CI; run before a PR

.PHONY: help build fmt fmt-check lint test soak vulncheck pr-ready

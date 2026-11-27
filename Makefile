# Blueprint build entry points. `make help` lists targets.
SHELL := bash
.DEFAULT_GOAL := help

MODULE   := $(shell go list -m)
VERSION  ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
COMMIT   ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo none)
DATE     ?= $(shell date -u +%Y-%m-%dT%H:%M:%SZ)
LDFLAGS  := -s -w -X $(MODULE)/internal/version.Version=$(VERSION) -X $(MODULE)/internal/version.Commit=$(COMMIT) -X $(MODULE)/internal/version.Date=$(DATE)
BINARIES := bp-agent bp-hub bp
GOOS     ?= $(shell go env GOOS)
GOARCH   ?= $(shell go env GOARCH)
TOOLS    := $(CURDIR)/bin/tools
# Pinned tool versions (bump deliberately; keep in sync with .github/workflows/ci.yml)
GOVULNCHECK_VERSION := v1.10.0
IMAGE_REPO ?= ghcr.io/garymackenzie/blueprint
GOVULNCHECK := $(shell command -v govulncheck 2>/dev/null || echo $(TOOLS)/govulncheck)

.PHONY: help
help: ## List targets
	@awk 'BEGIN{FS=":.*##"} /^[a-zA-Z_-]+:.*##/{printf "  \033[36m%-16s\033[0m %s\n",$$1,$$2}' $(MAKEFILE_LIST)

.PHONY: build
build: ## Build static binaries into ./bin/$(GOOS)-$(GOARCH)
	@mkdir -p bin/$(GOOS)-$(GOARCH)
	@for b in $(BINARIES); do \
		CGO_ENABLED=0 GOOS=$(GOOS) GOARCH=$(GOARCH) go build -trimpath -ldflags '$(LDFLAGS)' -o bin/$(GOOS)-$(GOARCH)/$$b ./cmd/$$b || exit 1; \
	done
	@ls -l bin/$(GOOS)-$(GOARCH)

.PHONY: test
test: ## Run unit tests with the race detector
	go test -race ./...

.PHONY: test-integration
test-integration: ## Run integration tests (needs Docker/kind)
	go test -race -tags integration ./...

.PHONY: cover
cover: ## Run tests and enforce per-package coverage thresholds
	./scripts/check-coverage.sh

.PHONY: lint
lint: ## Run golangci-lint
	golangci-lint run --build-tags integration ./...

.PHONY: fmt
fmt: ## Format code (gofumpt + goimports)
	golangci-lint fmt ./...

.PHONY: fmt-check
fmt-check: ## Fail if code is not formatted
	@diff="$$(golangci-lint fmt --diff ./... 2>&1)"; if [[ -n "$$diff" ]]; then echo "$$diff"; echo "run: make fmt"; exit 1; fi

.PHONY: vuln
vuln: ## Scan dependencies for known vulnerabilities
	$(GOVULNCHECK) ./...

.PHONY: proto
proto: ## Generate Go code from protobuf definitions (buf; definitions land in #14)
	@if [[ -f api/proto/buf.yaml ]]; then buf generate api/proto; else echo "no protobuf definitions yet (see #14)"; fi

.PHONY: tidy-check
tidy-check: ## Fail if go.mod/go.sum are not tidy
	@go mod tidy -diff

.PHONY: tools
tools: ## Install Go-based dev tools into ./bin/tools
	GOBIN=$(TOOLS) go install golang.org/x/vuln/cmd/govulncheck@$(GOVULNCHECK_VERSION)

.PHONY: check-fast
check-fast: fmt-check lint test ## Quick gate (used by the Claude Stop hook)

.PHONY: check
check: fmt-check tidy-check lint cover vuln build ## Everything CI runs

.PHONY: clean
clean: ## Remove build output
	rm -rf ./bin

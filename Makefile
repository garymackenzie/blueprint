# Blueprint build entry points. `make help` lists targets.
SHELL := bash
.DEFAULT_GOAL := help

MODULE   := $(shell go list -m)
VERSION  ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
COMMIT   ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo none)
DATE     ?= $(shell date -u +%Y-%m-%dT%H:%M:%SZ)
LDFLAGS  := -s -w -X $(MODULE)/internal/version.Version=$(VERSION) -X $(MODULE)/internal/version.Commit=$(COMMIT) -X $(MODULE)/internal/version.Date=$(DATE)
BINARIES := bp-agent bp-hub bp bp-sim
GOOS     ?= $(shell go env GOOS)
GOARCH   ?= $(shell go env GOARCH)
TOOLS    := $(CURDIR)/bin/tools
DEMO_SITES ?= 60
SCALE_SITES ?= 2000
# Pinned tool versions (bump deliberately; keep in sync with .github/workflows/ci.yml)
GOVULNCHECK_VERSION := v1.10.0
BUF_VERSION := v1.75.0
PROTOC_GEN_GO_VERSION := v1.36.12
K3D_VERSION := v5.9.0
IMAGE_REPO ?= ghcr.io/garymackenzie/blueprint
GOVULNCHECK := $(shell command -v govulncheck 2>/dev/null || echo $(TOOLS)/govulncheck)
BUF := $(shell command -v buf 2>/dev/null || echo $(TOOLS)/buf)
export PATH := $(TOOLS):$(PATH)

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
test-integration: ## Run integration tests (Postgres via BP_TEST_DATABASE_URL; cluster tests need BP_REQUIRE_CLUSTER=1)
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
proto: ## Lint protobuf definitions and regenerate Go code into api/gen
	cd api/proto && $(BUF) lint && $(BUF) generate

.PHONY: proto-check
proto-check: proto ## Fail if committed generated code is out of date
	@git diff --exit-code -- api/gen || { echo "generated code is stale: run make proto and commit"; exit 1; }
	@untracked="$$(git ls-files --others --exclude-standard -- api/gen)"; if [[ -n "$$untracked" ]]; then echo "$$untracked"; echo "untracked generated files: run make proto and commit"; exit 1; fi

.PHONY: proto-breaking
proto-breaking: ## Fail on breaking protobuf changes against origin/main (skips if main has no protos yet)
	@if git cat-file -e origin/main:api/proto/buf.yaml 2>/dev/null; then \
		$(BUF) breaking api/proto --against '.git#ref=origin/main,subdir=api/proto'; \
	else echo "origin/main has no protobuf definitions yet; skipping breaking-change check"; fi

.PHONY: tidy-check
tidy-check: ## Fail if go.mod/go.sum are not tidy
	@go mod tidy -diff

.PHONY: tools
tools: ## Install Go-based dev tools into ./bin/tools
	GOBIN=$(TOOLS) go install golang.org/x/vuln/cmd/govulncheck@$(GOVULNCHECK_VERSION)
	GOBIN=$(TOOLS) go install github.com/bufbuild/buf/cmd/buf@$(BUF_VERSION)
	GOBIN=$(TOOLS) go install google.golang.org/protobuf/cmd/protoc-gen-go@$(PROTOC_GEN_GO_VERSION)

.PHONY: tools-k3d
tools-k3d: ## Install pinned k3d into ./bin/tools (needed for make dev-fleet)
	GOBIN=$(TOOLS) go install github.com/k3d-io/k3d/v5@$(K3D_VERSION)

COMPOSE := docker compose -f deploy/compose/compose.yaml

.PHONY: dev-up
dev-up: ## Start the local dev stack (hub + Postgres + NATS) with Docker Compose
	$(COMPOSE) up -d --build
	@echo "hub: http://localhost:8080  (API token: dev-token)"
	@echo "tests: export BP_TEST_DATABASE_URL='postgres://blueprint:blueprint-dev@127.0.0.1:5432/blueprint?sslmode=disable'"

.PHONY: dev-down
dev-down: ## Stop the dev stack and delete its volumes
	$(COMPOSE) down -v

.PHONY: demo
demo: ## Demo: hub + DEMO_SITES (60) simulated sites in cities worldwide; then open http://localhost:8080, token dev-token
	SIM_SITES=$(DEMO_SITES) $(COMPOSE) --profile fleet up -d --build
	@echo "Open http://localhost:8080 and sign in with: dev-token   (make demo-down to stop)"

.PHONY: demo-down
demo-down: ## Stop the demo and delete its data
	$(COMPOSE) --profile fleet down -v

.PHONY: dev-fleet
dev-fleet: ## Dev fleet: compose stack + REAL k3d clusters with the real agent + bp-sim SITES (default 2+18)
	./scripts/dev-fleet.sh up

.PHONY: dev-fleet-down
dev-fleet-down: ## Tear down the dev fleet (k3d clusters + compose stack and volumes)
	./scripts/dev-fleet.sh down

.PHONY: ui
ui: ## Build the web UI (web/, React) into the hub's embed directory; needs Node 22+ (ADR-0015)
	cd web && npm ci --ignore-scripts --no-audit && npm run build
	@touch internal/hub/webui/dist/.gitkeep

.PHONY: ui-check
ui-check: ## Typecheck, test, audit and build the web UI (CI runs this)
	cd web && npm ci --ignore-scripts --no-audit && npm run typecheck && npm test && npm audit --omit=dev --audit-level=high && npm run build
	@touch internal/hub/webui/dist/.gitkeep

.PHONY: ui-dev
ui-dev: ## Run the web UI with hot reload against a hub on localhost:8080 (make dev-up)
	cd web && npm ci --ignore-scripts --no-audit && npm run dev

.PHONY: redfish-mockup
redfish-mockup: ## Run the firmware collector against DMTF's Redfish Mockup Server (pinned; needs python3, openssl) (#25)
	./scripts/redfish-mockup.sh

.PHONY: inventory-images
inventory-images: ## Run bp-agent inventory in SLE BCI 16, Tumbleweed and Ubuntu images; check driver and packages (#24)
	./scripts/inventory-images.sh

.PHONY: scale-test
scale-test: ## Scale and resync test (#28): SCALE_SITES (2000) simulated sites, production timings; needs BP_TEST_DATABASE_URL (BP_TEST_NATS_URL optional)
	BP_SCALE_SITES=$${BP_SCALE_SITES:-$(SCALE_SITES)} BP_SCALE_TICK=$${BP_SCALE_TICK:-10s} BP_SCALE_CHURN=$${BP_SCALE_CHURN:-0.05} \
	  BP_SCALE_HEARTBEAT=$${BP_SCALE_HEARTBEAT:-30s} BP_SCALE_LAG_WINDOW=$${BP_SCALE_LAG_WINDOW:-10m} BP_SCALE_OUTAGE=$${BP_SCALE_OUTAGE:-3m} \
	  go test -tags integration -run '^TestScale$$' -count=1 -timeout 90m -v ./test/scale/

.PHONY: soak-agent
soak-agent: build ## Agent footprint soak (#28): MODE=node|cluster for DURATION (1h) after WARMUP (10m); see scripts/soak-agent.sh
	./scripts/soak-agent.sh $(MODE)

.PHONY: footprint-agent
footprint-agent: ## Cluster agent footprint on 3-node K3s (k3d) with PODS=200 pods; fails over 50 MiB / 50m
	./scripts/footprint-agent.sh up

.PHONY: footprint-agent-down
footprint-agent-down: ## Delete the footprint test's k3d cluster
	./scripts/footprint-agent.sh down

.PHONY: drift-clean-check
drift-clean-check: ## Dev fleet: push the baseline; every site reports only the expected unknowns (#37)
	./scripts/drift-scenarios.sh clean-check

.PHONY: drift-scenarios
drift-scenarios: ## Dev fleet: seeded drift scenarios, ACTION=run|inject|revert|list [SCENARIO=ID] [SITE=S] (#37)
	./scripts/drift-scenarios.sh $(or $(ACTION),run) $(SCENARIO) $(if $(SITE),--site $(SITE))

.PHONY: dev-fleet-status
dev-fleet-status: ## Show dev fleet endpoints and status
	./scripts/dev-fleet.sh status

.PHONY: dev-logs
dev-logs: ## Follow dev stack logs
	$(COMPOSE) logs -f

.PHONY: helm-lint
helm-lint: ## Lint and render the Helm charts
	helm lint deploy/helm/hub --set database.url=postgres://lint@localhost/lint
	helm template hub deploy/helm/hub --set database.existingSecret=lint >/dev/null
	helm template hub deploy/helm/hub --set database.existingSecret=lint --set ca.mode=managed --set ca.existingSecret=ca --set tunnel.hostnames={hub.lab} \
		--set nats.url=tls://nats:4222 --set nats.auth.existingSecret=nats --set nats.auth.credsKey=hub.creds \
		--set nats.tls.existingSecret=nats-tls --set nats.tls.clientCert=true | grep -q BP_NATS_CERT
	helm template hub deploy/helm/hub --set database.existingSecret=lint --set ca.mode=managed --set ca.existingSecret=ca --set tunnel.hostnames={hub.lab} \
		--set ingress.enabled=true --set ingress.host=hub.lab | grep -A1 BP_RELAY_REGISTRATION_UPSTREAM | grep -q 'hub.lab:443'
	helm template hub deploy/helm/hub --set database.existingSecret=lint --set desiredGit.existingSecret=git \
		--set-string 'desiredGit.config=fleets: []' | grep -q BP_DESIRED_GIT
	helm lint deploy/helm/agent --set identity.fleet=f --set identity.site=s --set identity.cluster=c
	helm template agent deploy/helm/agent --set identity.fleet=f --set identity.site=s --set identity.cluster=c >/dev/null

.PHONY: e2e-hub
e2e-hub: ## Deploy hub image + chart into kind cluster 'blueprint-ci' and check readiness
	./scripts/e2e-hub.sh

.PHONY: e2e-agent
e2e-agent: ## Deploy agent image + chart into kind cluster 'blueprint-ci'; check RBAC, identity, RSS budget
	./scripts/e2e-agent.sh

.PHONY: check-fast
check-fast: fmt-check lint test ## Quick gate (used by the Claude Stop hook)

.PHONY: check
check: fmt-check tidy-check proto-check lint helm-lint cover vuln build ## Everything CI runs

.PHONY: clean
clean: ## Remove build output
	rm -rf ./bin

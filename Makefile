# TritonDrive -- development tasks.
#
# Go sources live under src/, so every target scopes itself to ./src/... .

BINDIR   := bin
PKGS     := ./src/...
VERSION  ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS  := -X main.version=$(VERSION)

.DEFAULT_GOAL := help

.PHONY: help
help: ## Show this help
	@grep -hE '^[a-zA-Z_-]+:.*?## ' $(MAKEFILE_LIST) \
	  | awk 'BEGIN{FS=":.*?## "}{printf "  \033[36m%-14s\033[0m %s\n", $$1, $$2}'

.PHONY: tidy
tidy: ## Sync go.mod/go.sum
	go mod tidy

.PHONY: build
build: ## Build all commands into ./bin
	@mkdir -p $(BINDIR)
	go build -ldflags '$(LDFLAGS)' -o $(BINDIR)/ ./src/cmd/...

.PHONY: test
test: ## Run unit tests
	go test -race -count=1 $(PKGS)

# CI runs the unit tests in PARTS parts at once. Part 1 is the control
# plane's server packages, the slowest; the other parts share the rest out
# in turn, so new packages are always in one.
.PHONY: test-part
test-part: ## Run part PART of PARTS of the unit tests, such as PART=2 PARTS=4
	@[ "$(PARTS)" -ge 2 ] && [ "$(PART)" -ge 1 ] && [ "$(PART)" -le "$(PARTS)" ] \
	  || { echo "say which part, such as PART=2 PARTS=4"; exit 1; }
	go test -race -count=1 $$(if [ "$(PART)" = 1 ]; then go list ./src/internal/server/...; \
	  else go list $(PKGS) | grep -Ev '/src/internal/server(/|$$)' \
	    | awk -v n=$$(($(PARTS) - 1)) -v i=$$(($(PART) - 1)) 'NR % n == i % n'; fi)

.PHONY: test-l1
test-l1: ## Run only the Layer 1 (block store) tests, verbosely
	go test -race -count=1 -v ./src/internal/blockstore/...

.PHONY: test-writelog
test-writelog: ## Run the vfs tests again, every file with the write log (ADR-0054)
	TD_TEST_WRITELOG=1 go test -race -count=1 ./src/internal/vfs/

.PHONY: test-integration
test-integration: ## Run integration tests (needs Docker)
	go test -race -count=1 -tags=integration ./test/...

.PHONY: cover
cover: ## Unit tests with a coverage report
	go test -race -count=1 -coverprofile=coverage.out $(PKGS)
	go tool cover -func=coverage.out | tail -1

.PHONY: vet
vet: ## Run go vet
	go vet $(PKGS)

.PHONY: fmt
fmt: ## Format sources
	gofmt -s -w ./src ./test

.PHONY: fmt-check
fmt-check: ## Fail if sources are not formatted
	@out=$$(gofmt -s -l ./src ./test); \
	if [ -n "$$out" ]; then echo "not gofmt'd:"; echo "$$out"; exit 1; fi

.PHONY: lint
lint: ## Run golangci-lint if installed
	@command -v golangci-lint >/dev/null 2>&1 \
	  && golangci-lint run $(PKGS) \
	  || echo "golangci-lint not installed; skipping"

# The CSI driver (ADR-0047) is a Go module of its own: ./src/... leaves it
# out.
CSI := src/cmd/tritondrive-csi

.PHONY: csi-test
csi-test: ## Vet and test the CSI driver, csi-sanity included
	cd $(CSI) && go vet ./... && go test -race -count=1 ./...

.PHONY: check
check: fmt-check vet test test-writelog csi-test ## Everything CI runs

# ---- Docker: no local Go toolchain needed ---------------------------------

COMPOSE_TEST := docker compose -f build/docker/compose.test.yaml

.PHONY: docker-test
docker-test: ## Run `make check` inside the Go container (what CI runs)
	$(COMPOSE_TEST) run --rm test

.PHONY: docker-web
docker-web: ## Type-check, test and build the web application in the Node container
	$(COMPOSE_TEST) run --rm web

.PHONY: run
run: ## Build and run a node at http://localhost:8080 (docker compose)
	docker compose -f deployments/compose.yaml up --build

.PHONY: e2e-smoke
e2e-smoke: ## End-to-end bench, smoke run: every protocol against cloudsim (test/e2e)
	sh test/e2e/run.sh smoke

.PHONY: e2e-files
e2e-files: ## End-to-end bench, files run: files written over one protocol and read over the others
	sh test/e2e/run.sh files

.PHONY: e2e-speed
e2e-speed: ## End-to-end bench, speed run: every client, cold and warm, cloud profiles, fio, browsing (under two hours)
	sh test/e2e/run.sh speed

.PHONY: e2e-pool
e2e-pool: ## End-to-end bench, pool run: rebalancing and daily limits on Drive accounts that fill up
	sh test/e2e/run.sh pool

.PHONY: e2e-losses
e2e-losses: ## End-to-end bench, losses run: shards lost and damaged, outages, throttling, full and revoked accounts, TritonDrive killed
	sh test/e2e/run.sh losses

.PHONY: e2e-recovery
e2e-recovery: ## End-to-end bench, recovery run: a lost machine replaced, the pool imported with the recovery key
	sh test/e2e/run.sh recovery

.PHONY: e2e-k8s
e2e-k8s: ## End-to-end bench, k8s run: the CSI driver in a kind cluster, a pod's private volume through a restart
	sh test/e2e/run.sh k8s

.PHONY: e2e-conformance
e2e-conformance: ## End-to-end bench: the S3 and Drive drivers against cloudsim
	sh test/e2e/run.sh conformance

.PHONY: docker-image
docker-image: ## Build the runtime image
	docker build -f build/docker/Dockerfile --target runtime \
	  --build-arg VERSION=$(VERSION) -t tritondrive:$(VERSION) .

.PHONY: clean
clean: ## Remove build output
	rm -rf $(BINDIR) coverage.out

.PHONY: build build-faces install clean test test-fast test-smoke bench lint lint-tools fmt tidy modules-check jev-record help \
	build-linux-amd64 build-linux-arm64 \
	build-darwin-amd64 build-darwin-arm64 \
	build-all

# Binary name
BINARY_NAME=codeeagle
# Version (can be overridden)
# Module tags are excluded: pkg/jev is released on its own `pkg/jev/vX.Y.Z`
# tags, and without a filter the nearest of those becomes the application's
# reported version, so `codeeagle version` would print a library's number.
VERSION?=$(shell git describe --tags --always --dirty --exclude='pkg/*' 2>/dev/null || echo "dev")
COMMIT?=$(shell git rev-parse HEAD 2>/dev/null || echo "unknown")
BUILD_DATE?=$(shell date -u +%Y-%m-%dT%H:%M:%SZ)
# Build directory
BUILD_DIR=bin

# Go parameters
GOCMD=go
GOBUILD=$(GOCMD) build
GOCLEAN=$(GOCMD) clean
GOTEST=$(GOCMD) test
GOMOD=$(GOCMD) mod
GOFMT=gofmt

# pkg/jev, pkg/kit and pkg/llm are separate modules (see go.work), so the
# root's ./... no longer reaches them: every target that walks the tree names
# each one.
PACKAGES=./... ./pkg/jev/... ./pkg/kit/... ./pkg/llm/...

# The nested modules other projects depend on. modules-check builds each one
# as a consumer does: outside the workspace and without cgo.
MODULES=pkg/jev pkg/kit pkg/llm

# The eval executable is isolated from application dependencies and x/tools
# stays in its own module.
EVAL_SET ?= eval/questions/ce-smoke.jsonl
EVAL_CE_SET = $(filter ce eval/questions/ce-smoke.jsonl eval/questions/ce.jsonl,$(EVAL_SET))
# Machine-specific locations (the pinned checkout, external question sets) go in
# the untracked eval/local.mk, e.g. `EVAL_REPO = /path/to/ce-pin`.
-include eval/local.mk
EVAL_REPO ?= $(error set EVAL_REPO (or put it in eval/local.mk) to the checkout the questions are about)
EVAL_HEAD ?= $(if $(EVAL_CE_SET),1e11f2f,$(error set EVAL_HEAD to the commit EVAL_REPO must be at))
EVAL_OUT ?= $(CURDIR)/eval/runs/$(shell date -u +%Y%m%dT%H%M%SZ)
EVAL_BINARY ?= $(CURDIR)/bin/codeeagle
EVAL_SOURCE ?= $(if $(EVAL_CE_SET),$(CURDIR),)
EVAL_BINARY_SOURCE ?=
EVAL_HOME ?=
MIN_P ?= 0.95
MIN_R ?= 0.95

.PHONY: eval-retrieval
eval-retrieval:
	cd tools/agenteval && GOWORK=off CGO_ENABLED=0 $(GOCMD) build -o .cache/agenteval .
	tools/agenteval/.cache/agenteval retrieval --set "$(if $(filter ce,$(EVAL_SET)),$(CURDIR)/eval/questions/ce-smoke.jsonl,$(abspath $(EVAL_SET)))" --repo "$(EVAL_REPO)" --head "$(EVAL_HEAD)" --out "$(EVAL_OUT)" --binary "$(EVAL_BINARY)" $(if $(EVAL_SOURCE),--source "$(EVAL_SOURCE)",) $(if $(EVAL_BINARY_SOURCE),--binary-source "$(EVAL_BINARY_SOURCE)",) $(if $(EVAL_DB),--reuse-index --home "$(abspath $(EVAL_DB))",$(if $(EVAL_HOME),--home "$(abspath $(EVAL_HOME))",)) $(if $(EVAL_GATE),--gate "$(EVAL_GATE)" --min-p "$(MIN_P)" --min-r "$(MIN_R)",)

# --- Linter ---
# golangci-lint type-checks against the standard library's export data, so the
# linter binary must be built with a Go toolchain at least as new as the one
# compiling this module — otherwise it panics with
# "file requires newer Go version goX.Y (application built with goX.Z)".
# We therefore install a pinned version *from source* with the local toolchain
# instead of relying on whatever prebuilt binary happens to be on PATH.
# The release also fixes which x/tools reads that export data, and a Go patch
# release can outrun it: Go 1.27.2's export data version 5 is unreadable by
# v2.13.2 even when built with 1.27.2. Bump this when lint fails with "export
# data version N is greater than maximum supported version".
GOLANGCI_LINT_VERSION?=v2.15.0
GOBIN_DIR:=$(shell go env GOBIN)
ifeq ($(GOBIN_DIR),)
GOBIN_DIR:=$(shell go env GOPATH)/bin
endif
GOLANGCI_LINT=$(GOBIN_DIR)/golangci-lint
# Export-data compatibility is tied to the Go minor version (e.g. "go1.27").
GO_MINOR:=$(shell go env GOVERSION | cut -d. -f1-2)

# Build flags — inject version info via ldflags
LDFLAGS=-ldflags "-s -w \
  -X github.com/imyousuf/CodeEagle/internal/cli.Version=$(VERSION) \
  -X github.com/imyousuf/CodeEagle/internal/cli.Commit=$(COMMIT) \
  -X github.com/imyousuf/CodeEagle/internal/cli.BuildDate=$(BUILD_DATE)"

# --- Auto-detect optional build tags ---
# faces: requires OpenCV 4 (libopencv-dev)
HAS_OPENCV := $(shell pkg-config --exists opencv4 2>/dev/null && echo 1)
# poppler: requires poppler-glib (libpoppler-glib-dev). Without it PDF text is
# extracted in pure Go -- correct everywhere, but far slower on long documents
# (250 pages: 1.1s pure Go against 0.02s here). Optional for the same reason
# faces is: a system library cannot be assumed present, and requiring one stops
# the project cross-compiling to linux-arm64 and forces the library on anyone
# who only wants to compile or lint.
HAS_POPPLER := $(shell pkg-config --exists poppler-glib 2>/dev/null && echo 1)
# Accumulate tags for the smart build.
BUILD_TAGS :=
ifdef HAS_OPENCV
BUILD_TAGS += faces
endif
ifdef HAS_POPPLER
BUILD_TAGS += poppler
endif

# Collapse to comma-free, space-separated tag string for -tags flag.
TAGS_FLAG := $(strip $(BUILD_TAGS))

# Default target
all: build

## build: Build the binary (auto-detects faces support)
build:
	@mkdir -p $(BUILD_DIR)
ifneq ($(TAGS_FLAG),)
	@echo "Detected build tags: $(TAGS_FLAG)"
	$(GOBUILD) -tags "$(TAGS_FLAG)" $(LDFLAGS) -o $(BUILD_DIR)/$(BINARY_NAME) ./cmd/codeeagle
else
	$(GOBUILD) $(LDFLAGS) -o $(BUILD_DIR)/$(BINARY_NAME) ./cmd/codeeagle
endif

## build-minimal: Build without optional features (no faces)
build-minimal:
	@mkdir -p $(BUILD_DIR)
	$(GOBUILD) $(LDFLAGS) -o $(BUILD_DIR)/$(BINARY_NAME) ./cmd/codeeagle

## build-faces: Build with face detection support (requires libopencv-dev)
build-faces:
	@mkdir -p $(BUILD_DIR)
	$(GOBUILD) -tags faces $(LDFLAGS) -o $(BUILD_DIR)/$(BINARY_NAME) ./cmd/codeeagle

## build-info: Show detected optional dependencies
build-info:
	@echo "Optional dependency detection:"
	@echo "  OpenCV 4 (faces):   $(if $(HAS_OPENCV),YES,NO)"
	@echo "  poppler-glib (pdf): $(if $(HAS_POPPLER),YES,NO (pure Go fallback))"
	@echo ""
	@echo "Auto build tags: $(if $(TAGS_FLAG),$(TAGS_FLAG),(none))"

## install: Build and install to $GOPATH/bin (auto-detects faces support)
install:
ifneq ($(TAGS_FLAG),)
	@echo "Detected build tags: $(TAGS_FLAG)"
	$(GOCMD) install -tags "$(TAGS_FLAG)" $(LDFLAGS) ./cmd/codeeagle
else
	$(GOCMD) install $(LDFLAGS) ./cmd/codeeagle
endif

## build-linux-amd64: Build for Linux x86_64
build-linux-amd64:
	@mkdir -p $(BUILD_DIR)/linux-amd64
	CGO_ENABLED=1 GOOS=linux GOARCH=amd64 $(GOBUILD) $(LDFLAGS) -o $(BUILD_DIR)/linux-amd64/$(BINARY_NAME) ./cmd/codeeagle
	tar -czf $(BUILD_DIR)/$(BINARY_NAME)-linux-amd64.tar.gz -C $(BUILD_DIR)/linux-amd64 $(BINARY_NAME)
	@rm -rf $(BUILD_DIR)/linux-amd64

## build-linux-arm64: Build for Linux ARM64
build-linux-arm64:
	@mkdir -p $(BUILD_DIR)/linux-arm64
	CGO_ENABLED=1 GOOS=linux GOARCH=arm64 $(GOBUILD) $(LDFLAGS) -o $(BUILD_DIR)/linux-arm64/$(BINARY_NAME) ./cmd/codeeagle
	tar -czf $(BUILD_DIR)/$(BINARY_NAME)-linux-arm64.tar.gz -C $(BUILD_DIR)/linux-arm64 $(BINARY_NAME)
	@rm -rf $(BUILD_DIR)/linux-arm64

## build-darwin-amd64: Build for macOS x86_64
build-darwin-amd64:
	@mkdir -p $(BUILD_DIR)/darwin-amd64
	CGO_ENABLED=1 GOOS=darwin GOARCH=amd64 $(GOBUILD) $(LDFLAGS) -o $(BUILD_DIR)/darwin-amd64/$(BINARY_NAME) ./cmd/codeeagle
	tar -czf $(BUILD_DIR)/$(BINARY_NAME)-darwin-amd64.tar.gz -C $(BUILD_DIR)/darwin-amd64 $(BINARY_NAME)
	@rm -rf $(BUILD_DIR)/darwin-amd64

## build-darwin-arm64: Build for macOS ARM64 (Apple Silicon)
build-darwin-arm64:
	@mkdir -p $(BUILD_DIR)/darwin-arm64
	CGO_ENABLED=1 GOOS=darwin GOARCH=arm64 $(GOBUILD) $(LDFLAGS) -o $(BUILD_DIR)/darwin-arm64/$(BINARY_NAME) ./cmd/codeeagle
	tar -czf $(BUILD_DIR)/$(BINARY_NAME)-darwin-arm64.tar.gz -C $(BUILD_DIR)/darwin-arm64 $(BINARY_NAME)
	@rm -rf $(BUILD_DIR)/darwin-arm64

## build-all: Build for all platforms
build-all: build-linux-amd64 build-linux-arm64 build-darwin-amd64 build-darwin-arm64
	@echo "Built archives for all platforms in $(BUILD_DIR)/"
	@ls -lh $(BUILD_DIR)/*.tar.gz 2>/dev/null || true

## clean: Clean build artifacts
clean:
	$(GOCLEAN)
	rm -rf $(BUILD_DIR)

## test: Run tests with race detector
test:
	$(GOTEST) -race -v $(PACKAGES)

## test-fast: Run tests without race detector
test-fast:
	$(GOTEST) -v $(PACKAGES)

## test-smoke: Run smoke tests requiring real LLM APIs
test-smoke:
	$(GOTEST) ./... -tags=llm_smoke -v -count=1 -timeout=120s

# Go's JSON event stream includes benchmark output, allocation counts, platform
# metadata and the final pass/fail event. Preserve failures in the output file
# and propagate go test's exit status (no tee pipeline to hide a failed run).
BENCH_OUT ?= $(CURDIR)/bench-out
BENCH_TIME ?= 1x
BENCH_PATTERN ?= .

## bench: Run offline synthetic benchmarks; write BENCH_OUT/baseline.jsonl
bench:
	@mkdir -p "$(BENCH_OUT)"
	$(GOTEST) -race -count=1 -run '^$$' -bench "$(BENCH_PATTERN)" -benchtime "$(BENCH_TIME)" -benchmem -json ./internal/bench/... > "$(BENCH_OUT)/baseline.jsonl"
	@echo "Benchmark JSON: $(BENCH_OUT)/baseline.jsonl"

## lint: Run linter
lint: lint-tools
	$(GOLANGCI_LINT) run $(PACKAGES)

## lint-tools: Install the pinned golangci-lint, built with the local Go toolchain
lint-tools:
	@if ! $(GOLANGCI_LINT) version 2>/dev/null | grep -q "version $(GOLANGCI_LINT_VERSION:v%=%) built with $(GO_MINOR)"; then \
		echo "Installing golangci-lint $(GOLANGCI_LINT_VERSION) built with $$(go env GOVERSION)..."; \
		go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@$(GOLANGCI_LINT_VERSION); \
	fi

## fmt: Format code
fmt:
	$(GOFMT) -s -w .

## modules-check: Build each nested module as a consumer would, and check the application's pins on them
# The workspace makes everything build against the working copy, which hides
# three things a consumer would hit: a nested module importing the
# application's code (the internal rule goes by path, so pkg/kit may import
# internal/...), a cgo dependency, and a pin naming an older commit. Each module
# is therefore built, vetted and tested with GOWORK=off and CGO_ENABLED=0, its
# imports and modules are checked, and so is the application against its pins.
modules-check:
	cd tools/agenteval && GOWORK=off CGO_ENABLED=0 $(GOCMD) build -o .cache/agenteval . && GOWORK=off CGO_ENABLED=0 $(GOCMD) vet ./... && GOWORK=off CGO_ENABLED=0 $(GOTEST) ./... && GOWORK=off $(GOMOD) tidy -diff
	@set -e; for m in $(MODULES); do \
		echo "== $$m"; \
		( cd $$m && GOWORK=off CGO_ENABLED=0 $(GOBUILD) ./... \
			&& GOWORK=off CGO_ENABLED=0 $(GOCMD) vet ./... \
			&& GOWORK=off CGO_ENABLED=0 $(GOTEST) -count=1 ./... \
			&& GOWORK=off $(GOMOD) tidy -diff ); \
		leaks=$$(cd $$m && GOWORK=off CGO_ENABLED=0 $(GOCMD) list -deps -test ./... \
			| grep '^github.com/imyousuf/CodeEagle/' | grep -v '^github.com/imyousuf/CodeEagle/pkg/' || true); \
		if [ -n "$$leaks" ]; then echo "$$m imports application code:"; echo "$$leaks"; exit 1; fi; \
		cgo=$$(cd $$m && GOWORK=off $(GOCMD) list -m all | grep -E 'go-tree-sitter|gocv|poppler' || true); \
		if [ -n "$$cgo" ]; then echo "$$m depends on a cgo module:"; echo "$$cgo"; exit 1; fi; \
	done
	@echo "== application against its pins"
	GOWORK=off $(GOBUILD) ./...
	GOWORK=off $(GOCMD) vet ./...
	./scripts/check-module-pins.sh

## tidy: Tidy and verify dependencies
tidy:
	$(GOMOD) tidy
	$(GOMOD) verify

## jev-record: Re-record pkg/jev's fixture corpus from the live Jev service (paid; GROUP=<name> narrows it)
jev-record:
	@if [ -z "$$TYPESAFE_API_KEY$$JEV_API_KEY$$JEV_KEYRING_ACCOUNT" ]; then \
		echo "jev-record: set TYPESAFE_API_KEY, or JEV_KEYRING_ACCOUNT to read the key from the keyring" >&2; exit 1; \
	fi
	python3 pkg/jev/testdata/record_corpus.py $(GROUP)
	cd pkg/jev && $(GOTEST) ./... -count=1

## help: Show this help
help:
	@echo "Usage: make [target]"
	@echo ""
	@echo "Targets:"
	@sed -n 's/^##//p' $(MAKEFILE_LIST) | column -t -s ':' | sed 's/^/ /'

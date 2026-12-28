# go-dsc build and maintenance tasks. Run `make help` for a list.

GO      ?= go
BIN_DIR ?= bin
PKGS    ?= ./...
# Code generation tools live in their own module (tools/go.mod).
TOOL    := $(GO) tool -modfile=$(CURDIR)/tools/go.mod

# Compares the Go API with the last release.
GORELEASE := golang.org/x/exp/cmd/gorelease@v0.0.0-20261221221335-b60be12c2001

# Every directory under cmd/ is a binary.
CMDS := $(notdir $(patsubst %/,%,$(wildcard cmd/*/)))

.DEFAULT_GOAL := all

.PHONY: all
all: check build ## Run all checks, then build every binary

.PHONY: build
build: ## Build every binary in cmd/ into $(BIN_DIR)/
	@mkdir -p $(BIN_DIR)
	@for cmd in $(CMDS); do \
		echo "$(GO) build -o $(BIN_DIR)/$$cmd ./cmd/$$cmd"; \
		$(GO) build -o $(BIN_DIR)/$$cmd ./cmd/$$cmd || exit 1; \
	done

.PHONY: run
run: ## Run a binary: make run CMD=<name> ARGS="..."
	@test -n "$(CMD)" || { echo "usage: make run CMD=<name> ARGS=\"...\" (one of: $(CMDS))"; exit 2; }
	$(GO) run ./cmd/$(CMD) $(ARGS)

.PHONY: generate
generate: ## Regenerate code: protocol messages from messages.spec, gRPC from api/*.proto
	$(GO) generate $(PKGS)
	cd api && $(TOOL) buf lint && $(TOOL) buf generate

.PHONY: proto-check
proto-check: ## Lint api/*.proto and fail if the generated gRPC code is stale
	@cd api && $(TOOL) buf lint
	@tmp="$$(mktemp -d)"; trap 'rm -rf "$$tmp"' EXIT; \
	(cd api && $(TOOL) buf generate -o "$$tmp") && \
	for f in $$(cd "$$tmp" && find . -name '*.go'); do \
		cmp -s "$$tmp/$$f" "api/$$f" || { echo "api/$$f is stale (run 'make generate')"; exit 1; }; \
	done

.PHONY: fuzz
fuzz: ## Fuzz the protocol decoder: make fuzz FUZZTIME=5m
	$(GO) test -run '^$$' -fuzz=FuzzDecode -fuzztime=$(or $(FUZZTIME),30s) ./protocol

.PHONY: test
test: ## Run tests with the race detector (also checks generated code is current)
	$(GO) test -race -timeout 2m $(PKGS)

.PHONY: cover
cover: ## Run tests and write coverage to coverage.out
	$(GO) test -coverprofile=coverage.out $(PKGS)
	$(GO) tool cover -func=coverage.out

.PHONY: fmt
fmt: ## Format all Go source in place
	gofmt -s -w .

.PHONY: fmt-check
fmt-check: ## Fail if any Go source is not gofmt-formatted
	@out="$$(gofmt -s -l .)"; \
	if [ -n "$$out" ]; then echo "Files need gofmt (run 'make fmt'):"; echo "$$out"; exit 1; fi

.PHONY: fix
fix: ## Apply `go fix` modernizations in place
	$(GO) fix $(PKGS)

.PHONY: fix-check
fix-check: ## Fail if `go fix` would change anything
	$(GO) fix -diff $(PKGS)

.PHONY: vet
vet: ## Run go vet
	$(GO) vet $(PKGS)

.PHONY: tidy
tidy: ## Tidy go.mod and go.sum (and tools/go.mod)
	$(GO) mod tidy
	cd tools && $(GO) mod tidy

.PHONY: tidy-check
tidy-check: ## Fail if go.mod or go.sum (or tools/go.mod) are not tidy
	$(GO) mod tidy -diff
	cd tools && $(GO) mod tidy -diff

.PHONY: check
check: fmt-check fix-check vet tidy-check proto-check test ## Run every check (what CI should run)

.PHONY: release-check
release-check: ## Check that VERSION can be released: make release-check VERSION=v0.2.0
	@echo "$(VERSION)" | grep -Eq '^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(-[0-9A-Za-z.-]+)?$$' || \
		{ echo "VERSION must be semver with a v, such as v0.2.0"; exit 2; }
	@test -z "$$(git status --porcelain)" || { echo "the working tree isn't clean"; exit 1; }
	@test "$$(git branch --show-current)" = main || { echo "not on main"; exit 1; }
	@git fetch -q --tags origin
	@test "$$(git rev-parse HEAD)" = "$$(git rev-parse origin/main)" || { echo "main and origin/main differ"; exit 1; }
	@! git rev-parse -q --verify "refs/tags/$(VERSION)" >/dev/null || { echo "$(VERSION) already exists"; exit 1; }
	$(MAKE) check build
	@# Built with its own, older Go version, it can't read this module.
	GOTOOLCHAIN=$(shell $(GO) env GOVERSION) $(GO) run $(GORELEASE) -version=$(VERSION) $(if $(shell git tag -l 'v*'),,-base=none)

.PHONY: clean
clean: ## Remove build output
	rm -rf $(BIN_DIR) coverage.out

.PHONY: help
help: ## List targets
	@grep -E '^[a-zA-Z_-]+:.*## ' $(MAKEFILE_LIST) | \
		awk 'BEGIN {FS = ":.*## "}; {printf "  %-12s %s\n", $$1, $$2}'

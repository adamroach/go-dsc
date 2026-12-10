# go-dsc build and maintenance tasks. Run `make help` for a list.

GO      ?= go
BIN_DIR ?= bin
PKGS    ?= ./...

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
generate: ## Regenerate code (protocol/messages_gen.go from messages.spec, ...)
	$(GO) generate $(PKGS)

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
tidy: ## Tidy go.mod and go.sum
	$(GO) mod tidy

.PHONY: tidy-check
tidy-check: ## Fail if go.mod or go.sum are not tidy
	$(GO) mod tidy -diff

.PHONY: check
check: fmt-check fix-check vet tidy-check test ## Run every check (what CI should run)

.PHONY: clean
clean: ## Remove build output
	rm -rf $(BIN_DIR) coverage.out

.PHONY: help
help: ## List targets
	@grep -E '^[a-zA-Z_-]+:.*## ' $(MAKEFILE_LIST) | \
		awk 'BEGIN {FS = ":.*## "}; {printf "  %-12s %s\n", $$1, $$2}'

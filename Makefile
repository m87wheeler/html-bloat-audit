# html-bloat-audit — see what a page's HTML is actually made of.

BIN    ?= html-bloat-audit
URL    ?=
OUT    ?=
BUDGET ?=
TOP    ?=
ARGS   ?=

# Release targets for `make dist` (GOOS/GOARCH pairs).
PLATFORMS ?= darwin/arm64 darwin/amd64 linux/amd64 linux/arm64 windows/amd64

# Build CLI flags from the optional variables.
FLAGS := $(if $(OUT),-o $(OUT)) $(if $(BUDGET),-budget-kb $(BUDGET)) $(if $(TOP),-top $(TOP)) $(ARGS)

.DEFAULT_GOAL := help
.PHONY: help run build audit test fmt vet check dist clean check-url

help: ## Show this help
	@echo "Usage: make <target> [VAR=value ...]"
	@echo ""
	@echo "Targets:"
	@awk 'BEGIN {FS = ":.*## "} /^[a-zA-Z_-]+:.*## / {printf "  \033[36m%-8s\033[0m %s\n", $$1, $$2}' $(MAKEFILE_LIST)
	@echo ""
	@echo "Variables:"
	@echo "  URL      Page URL or local .html file (required for run/audit)"
	@echo "  OUT      Output markdown path      (-o; default bloat-report-<slug>.md)"
	@echo "  BUDGET   HTML size budget in KB    (-budget-kb)"
	@echo "  TOP      Rows per table            (-top; default 15)"
	@echo "  ARGS     Extra flags passed through, e.g. ARGS='-min-repeat-bytes 200'"
	@echo "  BIN      Binary name               (default $(BIN))"
	@echo ""
	@echo "Examples:"
	@echo "  make run URL=https://yoursite.com/driving"
	@echo "  make run URL=https://yoursite.com/driving OUT=driving.md BUDGET=150"
	@echo "  make build && ./$(BIN) https://yoursite.com/driving"
	@echo "  make audit URL=saved_page.html"

run: check-url ## Run the audit via 'go run' (needs URL=...)
	go run . "$(URL)" $(FLAGS)

build: $(BIN) ## Build the binary (see BIN)

$(BIN): main.go go.mod
	go build -o $(BIN) .

audit: check-url $(BIN) ## Build (if needed) and run the binary (needs URL=...)
	./$(BIN) "$(URL)" $(FLAGS)

test: ## Run the tests
	go test ./...

fmt: ## Format Go source
	go fmt ./...

vet: ## Run go vet
	go vet ./...

check: ## Check formatting, vet and test (what CI runs)
	@test -z "$$(gofmt -l .)" || { echo "gofmt needed on:"; gofmt -l .; exit 1; }
	go vet ./...
	go test ./...

dist: ## Cross-compile release binaries into dist/
	@rm -rf dist && mkdir -p dist
	@for p in $(PLATFORMS); do \
		os=$${p%/*}; arch=$${p#*/}; ext=; \
		[ "$$os" = windows ] && ext=.exe; \
		out=dist/$(BIN)-$$os-$$arch$$ext; \
		echo "building $$out"; \
		CGO_ENABLED=0 GOOS=$$os GOARCH=$$arch go build -trimpath -ldflags="-s -w" -o $$out . || exit 1; \
	done

clean: ## Remove the binary, dist/ and generated reports
	rm -rf $(BIN) dist bloat-report-*.md

check-url:
	@if [ -z "$(URL)" ]; then \
		echo "error: URL is required, e.g. make run URL=https://yoursite.com/driving" >&2; \
		exit 1; \
	fi

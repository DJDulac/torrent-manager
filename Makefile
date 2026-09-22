# Every target here is a thin wrapper over a plain `go` command. The
# Makefile is a convenience, never a requirement: the project builds and
# tests with the Go toolchain alone.

BINARY  ?= tm
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
COMMIT  ?= $(shell git rev-parse HEAD 2>/dev/null || echo none)
DATE    ?= $(shell date -u +%Y-%m-%dT%H:%M:%SZ)

LDFLAGS := -s -w \
	-X main.version=$(VERSION) \
	-X main.commit=$(COMMIT) \
	-X main.date=$(DATE)

.PHONY: help build run test race vet fmt check jscheck clean dist

help: ## Show this help
	@grep -hE '^[a-z-]+:.*?## ' $(MAKEFILE_LIST) | \
		awk 'BEGIN {FS = ":.*?## "}; {printf "  %-10s %s\n", $$1, $$2}'

build: ## Build the binary
	CGO_ENABLED=0 go build -ldflags "$(LDFLAGS)" -o $(BINARY) ./cmd/tm

run: ## Run the server locally
	go run ./cmd/tm serve

test: ## Run the tests
	go test ./...

race: ## Run the tests under the race detector
	go test -race -count=1 ./...

vet: ## Run go vet
	go vet ./...

fmt: ## Format everything
	gofmt -l -w .

jscheck: ## Parse the frontend module graph (needs no JS toolchain)
	cd tools/jscheck && go run . ../../web/js/main.js

check: fmt vet race jscheck ## Everything CI would run

clean: ## Remove build artifacts
	rm -f $(BINARY)
	rm -rf dist

dist: ## Cross-compile release binaries
	@mkdir -p dist
	@for target in linux/amd64 linux/arm64 darwin/arm64 windows/amd64; do \
		os=$${target%/*}; arch=$${target#*/}; \
		ext=""; [ "$$os" = "windows" ] && ext=".exe"; \
		echo "building dist/$(BINARY)-$$os-$$arch$$ext"; \
		CGO_ENABLED=0 GOOS=$$os GOARCH=$$arch \
			go build -ldflags "$(LDFLAGS)" -o dist/$(BINARY)-$$os-$$arch$$ext ./cmd/tm || exit 1; \
	done

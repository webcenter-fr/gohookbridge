NAME  := gohookbridge
MD_FILES := $(shell git ls-files '*.md' ':(exclude).opencode/*')

LDFLAGS := -s -w
FLAGS += -ldflags "$(LDFLAGS)" -buildvcs=true
OUTPUT_DIR = bin
TEST_FLAGS = -v 
COVERAGE_FLAGS = -coverprofile=coverage.out -covermode=atomic 
all: test lint web-build build

FORCE:


$(OUTPUT_DIR)/$(NAME): FORCE
	go build $(FLAGS)  -o $@ ./cmd/gohookbridge

$(OUTPUT_DIR)/$(NAME)-aarch64-linux: FORCE
	env GOARCH=arm64 GOOS=linux	go build $(FLAGS)   -o $@ ./cmd/gohookbridge

$(OUTPUT_DIR)/gohookbridge-client: FORCE
	go build $(FLAGS)  -o $@ ./cmd/gohookbridge-client

$(OUTPUT_DIR)/gohookbridge-client-aarch64-linux: FORCE
	env GOARCH=arm64 GOOS=linux	go build $(FLAGS)   -o $@ ./cmd/gohookbridge-client

$(OUTPUT_DIR)/gohookbridge-proxy: FORCE
	go build $(FLAGS)  -o $@ ./cmd/gohookbridge-proxy

$(OUTPUT_DIR)/gohookbridge-proxy-aarch64-linux: FORCE
	env GOARCH=arm64 GOOS=linux	go build $(FLAGS)   -o $@ ./cmd/gohookbridge-proxy

.PHONY: web-build
web-build:
	cd web && npm ci && npm run build

.PHONY: web-typecheck
web-typecheck:
	cd web && npm run typecheck

.PHONY: web-test
web-test:
	cd web && npm test

# web-build is required before `go test` because internal/web embeds
# static/* and the directory is gitignored (absent on a fresh checkout).
test: web-build web-test
	@go test $(TEST_FLAGS) ./...

.PHONY: test-integration
test-integration:
	@go test -tags integration ./tests/integration/...

.PHONY: test-raft-lifecycle
test-raft-lifecycle: ## canonical HA lifecycle gate (Dagger + pinned k3s)
	@mkdir -p tmp
	@VERSION=$$(git describe --tags --abbrev=0 2>/dev/null | sed 's/^v//'); [ -z "$$VERSION" ] && VERSION=dev; \
	  dagger call -m dagger/gohookbridge raft-lifecycle --source . --version "$$VERSION" > tmp/raft-lifecycle-report.md

.PHONY: stress
stress: ## deterministic retention/load proof (F11)
	@go test -tags integration -run 'TestRetainedBytesUnderBudget' -count=1 ./tests/integration/...


.PHONY: html-coverage
html-coverage: ## generate html coverage
	@mkdir -p tmp
	@go test $(COVERAGE_FLAGS) -coverprofile=tmp/c.out ./.../ && go tool cover -html=tmp/c.out

clean:
	@rm -rf $(OUTPUT_DIR)/$(NAME) $(OUTPUT_DIR)/gohookbridge-client $(OUTPUT_DIR)/gohookbridge-proxy $(OUTPUT_DIR)/$(NAME)-aarch64-linux

build: web-build clean
	@test -f internal/web/static/index.html || (echo "ERROR: internal/web/static/index.html missing after web-build. Check nuxt generate output." && exit 1)
	@echo "building."
	@mkdir -p $(OUTPUT_DIR)/
	@go build  $(FLAGS)  -o $(OUTPUT_DIR)/$(NAME) ./cmd/gohookbridge

build-client:
	@go build $(FLAGS) -o $(OUTPUT_DIR)/gohookbridge-client ./cmd/gohookbridge-client

build-proxy:
	@go build $(FLAGS) -o $(OUTPUT_DIR)/gohookbridge-proxy ./cmd/gohookbridge-proxy

build-all: build build-client build-proxy

lint: lint-go lint-md web-typecheck

lint-go:
	@echo "linting."
	golangci-lint version
	golangci-lint run ./...

.PHONY: lint-md
lint-md: ${MD_FILES} ## runs markdownlint on all markdown files
	@echo "Linting markdown files..."
	@markdownlint $(MD_FILES)

dev-server:
	reflex -r '.*\.(tmpl|go)' -s go run ./cmd/gohookbridge -- server --footer "Contact: <a href=\"https://twitter.com/me\">Me</a> - use it at your own risk"

fmt:
	@go fmt `go list ./...`

fumpt:
	@gofumpt -e -w -extra ./
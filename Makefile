SHELL := /bin/sh

ENV_FILE ?= env.local
-include $(ENV_FILE)

GO ?= go

BIN_DIR ?= $(CURDIR)/bin
TMP_DIR ?= $(CURDIR)/.tmp
PROTO_TOOLS_DIR ?= $(TMP_DIR)/proto-tools
BUF ?= $(PROTO_TOOLS_DIR)/buf
PROTO_PATH_ENV = PATH="$(PROTO_TOOLS_DIR):$$PATH"
DATABASE_URL ?= $(GITSLICE_DATABASE_URL)
ifeq ($(strip $(DATABASE_URL)),)
DATABASE_URL := postgres://localhost/gitslice_dev?sslmode=disable
endif
TEST_DATABASE_URL ?= $(GITSLICE_TEST_DATABASE_URL)
OBJECT_STORE_ROOT ?= $(TMP_DIR)/object-store
GIT_CACHE_ROOT ?= $(TMP_DIR)/git-cache
GRPC_ADDR ?= 127.0.0.1:50051
HTTP_ADDR ?= 127.0.0.1:8082
HTTP_ALLOWED_ORIGIN ?= http://127.0.0.1:5173
WEB_DIR ?= ../web
WORKERS_DIR ?= ../workers
WEB_HOST ?= 127.0.0.1
WEB_PORT ?= 5173
GIT_HTTP_ADDR ?= 127.0.0.1:8081
LOAD_WORKERS ?= 8
LOAD_STATUS_ITERATIONS ?= 4
LOAD_TWO_SLICE_EDITS ?= 100

GO_MODULES := proto build contracts codeintel server cli .
GO_PACKAGES := ./...
GO_FILES := $(shell find cmd ci build contracts codeintel server cli tests -name '*.go' -type f)

.DEFAULT_GOAL := help

.PHONY: help deps fmt vet test workers-test build check install dev-install run-server run-web server require-test-database-url cli rpc functional load proto-tools proto-lint proto-fmt proto clean

help: ## Show available targets.
	@awk 'BEGIN {FS = ":.*##"; printf "Usage: make <target>\n\nTargets:\n"} /^[a-zA-Z0-9_-]+:.*##/ {printf "  %-16s %s\n", $$1, $$2}' $(MAKEFILE_LIST)

deps: ## Download Go module dependencies.
	@for dir in $(GO_MODULES); do (cd "$$dir" && $(GO) mod download) || exit 1; done

fmt: ## Format Go source files.
	gofmt -w $(GO_FILES)

vet: ## Run go vet across all Go modules.
	@for dir in $(GO_MODULES); do (cd "$$dir" && $(GO) vet $(GO_PACKAGES)) || exit 1; done

test: ## Run the default Go test suite across all Go modules.
	@for dir in $(GO_MODULES); do (cd "$$dir" && $(GO) test $(GO_PACKAGES)) || exit 1; done

workers-test: ## Run unit tests for all Cloudflare Workers (sibling ../workers in gitslice:home).
	@for dir in ../workers/automation-dispatch ../workers/doorbell ../workers/edge-cache; do \
		printf '==> testing %s\n' "$$dir"; \
		(cd "$$dir" && pnpm test) || exit 1; \
	done

build: ## Build local gs and gitslice-server binaries into ./bin.
	mkdir -p $(BIN_DIR)
	$(GO) build -o $(BIN_DIR)/gs ./cmd/gs
	$(GO) build -o $(BIN_DIR)/gitslice-server ./cmd/gitslice-server

check: fmt vet test build ## Format, vet, test, and build.

install: ## Install CLI and server binaries into the active Go install path.
	$(GO) install ./cmd/...

dev-install: ## Install CLI and server binaries into ./bin for local development.
	mkdir -p $(BIN_DIR)
	GOBIN=$(BIN_DIR) $(GO) install ./cmd/...
	@printf "installed gs and gitslice-server into %s\\n" "$(BIN_DIR)"

run-server: ## Run the local server with PostgreSQL and filesystem object storage.
	mkdir -p $(OBJECT_STORE_ROOT) $(GIT_CACHE_ROOT)
	GITSLICE_DATABASE_URL="$(DATABASE_URL)" \
	GITSLICE_OBJECT_STORE_ROOT="$(OBJECT_STORE_ROOT)" \
	GITSLICE_GRPC_ADDR="$(GRPC_ADDR)" \
	GITSLICE_HTTP_ADDR="$(HTTP_ADDR)" \
	GITSLICE_HTTP_ALLOWED_ORIGIN="$(HTTP_ALLOWED_ORIGIN)" \
	GITSLICE_GIT_HTTP_ADDR="$(GIT_HTTP_ADDR)" \
	GITSLICE_GIT_CACHE_ROOT="$(GIT_CACHE_ROOT)" \
	$(GO) run ./cmd/gitslice-server

run-web: ## Run the web app Vite dev server locally (sibling ../web in gitslice:home).
	cd ../web && pnpm run dev --host "$(WEB_HOST)" --port "$(WEB_PORT)"

server: run-server ## Alias for run-server.

require-test-database-url:
	@if [ -z "$(strip $(TEST_DATABASE_URL))" ]; then \
		printf '%s\n' "GITSLICE_TEST_DATABASE_URL is required for real-Postgres tests."; \
		printf '%s\n' "Copy ops/env/env.example to env.local, set GITSLICE_TEST_DATABASE_URL, then rerun this target."; \
		exit 1; \
	fi

cli: require-test-database-url ## Run real-Postgres CLI e2e tests.
	GITSLICE_TEST_DATABASE_URL="$(TEST_DATABASE_URL)" $(GO) test -count=1 ./tests/cli -v

rpc: require-test-database-url ## Run real-Postgres RPC e2e tests.
	GITSLICE_TEST_DATABASE_URL="$(TEST_DATABASE_URL)" $(GO) test -count=1 ./tests/rpc -v

functional: cli rpc ## Run real-Postgres CLI and RPC e2e tests.

load: require-test-database-url ## Run opt-in load tests against local PostgreSQL.
	GITSLICE_TEST_DATABASE_URL="$(TEST_DATABASE_URL)" \
	GITSLICE_LOAD_WORKERS="$(LOAD_WORKERS)" \
	GITSLICE_LOAD_STATUS_ITERATIONS="$(LOAD_STATUS_ITERATIONS)" \
	GITSLICE_LOAD_TWO_SLICE_EDITS="$(LOAD_TWO_SLICE_EDITS)" \
	$(GO) test -count=1 -tags load ./tests/load -v

proto-tools: ## Install pinned buf CLI and Go protoc plugins into .tmp/proto-tools.
	./ci/proto/install-tools.sh "$(PROTO_TOOLS_DIR)"

proto-lint: proto-tools ## Lint and check formatting of .proto files with buf.
	$(PROTO_PATH_ENV) $(BUF) lint
	$(PROTO_PATH_ENV) $(BUF) format --diff --exit-code

proto-fmt: proto-tools ## Format all .proto files with buf format.
	$(PROTO_PATH_ENV) $(BUF) format -w

proto: proto-tools ## Regenerate protobuf, gRPC, Connect, server adapters, and (when sibling repos exist) config doc + web/worker TS files.
	$(PROTO_PATH_ENV) $(BUF) generate
	(cd server && $(GO) generate .)
	@if [ -d "$(WEB_DIR)" ]; then \
		(cd contracts && $(GO) generate ./configvalidate) && \
		mkdir -p "$(WEB_DIR)/src/gen" && \
		$(PROTO_PATH_ENV) $(BUF) generate --template buf.gen.web.yaml --path proto/core/v1; \
	elif [ "$(REQUIRE_DOWNSTREAM_CODEGEN)" = "1" ]; then \
		printf '%s\n' "missing WEB_DIR=$(WEB_DIR) (set WEB_DIR to regenerate web TypeScript stubs)" >&2; exit 1; \
	fi
	@if [ -d "$(WORKERS_DIR)" ]; then \
		mkdir -p "$(WORKERS_DIR)/edge-cache/src/gen" && \
		$(PROTO_PATH_ENV) $(BUF) generate --template buf.gen.workers.yaml --path proto/core/v1; \
		if [ -d "$(WORKERS_DIR)/workflow-dispatch" ]; then \
			mkdir -p "$(WORKERS_DIR)/workflow-dispatch/src/gen" && \
			$(PROTO_PATH_ENV) $(BUF) generate --template buf.gen.workflow-dispatch.yaml --path proto/core/v1; \
		fi; \
	elif [ "$(REQUIRE_DOWNSTREAM_CODEGEN)" = "1" ]; then \
		printf '%s\n' "missing WORKERS_DIR=$(WORKERS_DIR) (set WORKERS_DIR to regenerate worker TypeScript stubs)" >&2; exit 1; \
	fi

clean: ## Remove local build and development scratch directories.
	rm -rf $(BIN_DIR) $(TMP_DIR)

.PHONY: web-test help build test lint format clean up down db db-reset dev run stop restart prepush postpull init docker-build app-init app-dev app-build app-clean console-init console-dev console-build console-clean kiosk-reload renderer-init renderer-node renderer-build renderer-test renderer-e2e renderer-typecheck renderer-clean hopsim hopcrowd hoppers-long-test dev-setup serve runner-dist runner-image dev-runner

# Load .env so PG_PORT, REDIS_PORT, DATABASE_URL etc. are available to
# both Make recipes and child processes (go test reads DATABASE_URL).
# Each worktree pins its own ports here to avoid colliding with sibling
# checkouts (e.g. ../kit2).
ifneq (,$(wildcard .env))
include .env
export
endif

# Default target
help: ## Show this help message
	@echo "Available targets:"
	@grep -h -E '^[a-zA-Z_-]+:.*## ' $(MAKEFILE_LIST) | awk 'BEGIN {FS = ":.*## "}; {printf "  %-15s %s\n", $$1, $$2}'

# Pin the Go toolchain to the version CI uses.
#
# go.mod says `go 1.25.1`, which is a MINIMUM -- a newer local Go satisfies it
# and gets used instead. That divergence is not cosmetic: golangci-lint is
# pinned to v2.8.0, and on a newer Go it cannot decode the standard library's
# export data. It then reports a single typecheck error and runs NONE of the
# configured linters, so `make lint` fails for a reason that has nothing to do
# with your code while quietly checking none of it. That shipped two real
# findings to CI once; pinning here is what stops it happening again.
#
# Exported so every go invocation in a recipe agrees, and overridable
# (`make lint GOTOOLCHAIN=local`) for deliberately testing a newer toolchain.
GOTOOLCHAIN ?= go1.25.1
export GOTOOLCHAIN

# Build variables
BINARY_NAME=kit
MAIN_PATH=./cmd/kit
BUILD_DIR=./dist
VERSION?=$(shell git describe --tags --always --dirty 2>/dev/null || echo "dev")
COMMIT?=$(shell git rev-parse --short HEAD 2>/dev/null || echo "none")
DATE?=$(shell date -u +"%Y-%m-%dT%H:%M:%SZ")
LDFLAGS=-ldflags "-X github.com/mrdon/kit/internal/buildinfo.Version=$(VERSION) -X github.com/mrdon/kit/internal/buildinfo.Commit=$(COMMIT) -X github.com/mrdon/kit/internal/buildinfo.Date=$(DATE)"

build: app-build console-build renderer-build ## Build the binary (includes frontend + poster renderer)
	@echo "Building $(BINARY_NAME)..."
	@go build $(LDFLAGS) -o $(BUILD_DIR)/$(BINARY_NAME) $(MAIN_PATH)
	@echo "Built: $(BUILD_DIR)/$(BINARY_NAME)"

# Frontend lifecycle — the cards PWA (web/app), the console (web/console),
# and the shared chat widget (web/shared) form one npm workspace rooted at
# web/. Deps install + hoist to web/node_modules; each app builds in place.
WEB_DIR=web
APP_DIR=web/app
CONSOLE_DIR=web/console

$(WEB_DIR)/node_modules:
	@cd $(WEB_DIR) && npm ci

app-init: ## Install all frontend deps (npm workspaces)
	@echo "Installing frontend deps..."
	@cd $(WEB_DIR) && npm install

app-dev: ## Run Vite dev server for the cards PWA
	@cd $(APP_DIR) && npm run dev

app-build: $(WEB_DIR)/node_modules ## Build the cards PWA to web/app/dist
	@echo "Building frontend..."
	@cd $(APP_DIR) && npm run build

app-clean: ## Remove frontend build output + shared node_modules
	@rm -rf $(APP_DIR)/dist $(WEB_DIR)/node_modules

# Poster renderer — a Node service under renderer/ that kit starts as a child
# process (POSTER_RENDERER_DIR defaults to ./renderer when dist/server.js
# exists). Its own package: the native modules (sharp, resvg, isolated-vm)
# have nothing to do with the browser bundles.
RENDERER_DIR=renderer

# The renderer is pinned to the Node major prod runs (Dockerfile: node:22).
# isolated-vm is compiled for one Node ABI, so installing, testing and
# running it must all use the same Node; a newer one fails deep in node-gyp.
#
# The build never trusts whatever node is on PATH (nvm defaults, Homebrew
# kegs and system packages all drift). It downloads this exact version from
# nodejs.org into .tools/, checks it against the published SHA-256 sums, and
# uses only that. Bump the version here and in renderer/.nvmrc together;
# node_modules is reinstalled automatically when it changes.
RENDERER_NODE_VERSION=22.23.4
RENDERER_NODE_OS:=$(shell uname -s | tr '[:upper:]' '[:lower:]')
RENDERER_NODE_ARCH:=$(shell uname -m | sed -e 's/^x86_64$$/x64/' -e 's/^aarch64$$/arm64/')
RENDERER_NODE_DIST=node-v$(RENDERER_NODE_VERSION)-$(RENDERER_NODE_OS)-$(RENDERER_NODE_ARCH)
RENDERER_NODE_BIN=$(CURDIR)/.tools/$(RENDERER_NODE_DIST)/bin
RENDERER_PATH=$(RENDERER_NODE_BIN):$(PATH)
RENDERER_NPM=cd $(RENDERER_DIR) && PATH="$(RENDERER_PATH)" npm
RENDERER_DEPS_STAMP=$(RENDERER_DIR)/node_modules/.installed-with-node-v$(RENDERER_NODE_VERSION)
# Kit spawns the renderer with this node (see POSTER_RENDERER_NODE).
export POSTER_RENDERER_NODE ?= $(RENDERER_NODE_BIN)/node

renderer-node: $(RENDERER_NODE_BIN)/node

$(RENDERER_NODE_BIN)/node:
	@echo "Fetching Node $(RENDERER_NODE_VERSION) for the poster renderer..."
	@set -e; tmp=$$(mktemp -d); trap 'rm -rf "$$tmp"' EXIT; \
	base=https://nodejs.org/dist/v$(RENDERER_NODE_VERSION); \
	curl -fsSL -o "$$tmp/$(RENDERER_NODE_DIST).tar.gz" "$$base/$(RENDERER_NODE_DIST).tar.gz"; \
	curl -fsSL -o "$$tmp/SHASUMS256.txt" "$$base/SHASUMS256.txt"; \
	cd "$$tmp"; grep " $(RENDERER_NODE_DIST).tar.gz\$$" SHASUMS256.txt > sum.txt; \
	if command -v sha256sum >/dev/null; then sha256sum -c sum.txt; else shasum -a 256 -c sum.txt; fi; \
	mkdir -p "$(CURDIR)/.tools"; tar -xzf "$(RENDERER_NODE_DIST).tar.gz" -C "$(CURDIR)/.tools"
	@"$(RENDERER_NODE_BIN)/node" --version

# Reinstall from scratch whenever the pinned Node changes: native modules
# built against another Node's ABI fail at load time, not install time.
$(RENDERER_DEPS_STAMP): $(RENDERER_NODE_BIN)/node $(RENDERER_DIR)/package-lock.json
	@rm -rf $(RENDERER_DIR)/node_modules
	@$(RENDERER_NPM) install
	@touch $@

$(RENDERER_DIR)/node_modules: $(RENDERER_DEPS_STAMP)

renderer-init: $(RENDERER_DEPS_STAMP) ## Install poster renderer deps

renderer-build: renderer-node $(RENDERER_DIR)/node_modules ## Build the poster renderer to renderer/dist
	@echo "Building poster renderer..."
	@$(RENDERER_NPM) run build

renderer-typecheck: renderer-node $(RENDERER_DIR)/node_modules ## Typecheck the poster renderer
	@$(RENDERER_NPM) run typecheck

renderer-test: renderer-node $(RENDERER_DIR)/node_modules ## Run the poster renderer's tests (offline; builds first)
	@$(RENDERER_NPM) test

renderer-e2e: renderer-build ## Test Kit's Go side against the built renderer (fails if the test is skipped)
	@go test -race -count=1 -v -run '^TestRendererEndToEnd$$' ./internal/apps/posters > $(RENDERER_DIR)/dist/e2e.log 2>&1; \
	RESULT=$$?; cat $(RENDERER_DIR)/dist/e2e.log; \
	[ $$RESULT -eq 0 ] && grep -q -- '--- PASS: TestRendererEndToEnd' $(RENDERER_DIR)/dist/e2e.log

web-test: $(WEB_DIR)/node_modules ## Run the shared web components' tests (offline)
	@npm test --prefix $(WEB_DIR)/shared

renderer-clean: ## Remove renderer build output + node_modules
	@rm -rf $(RENDERER_DIR)/dist $(RENDERER_DIR)/node_modules

# Console SPA — the desktop web UI at /{slug}/web; same workspace as the
# PWA, so deps are already installed by app-init. dist/ is embedded via
# //go:embed in web/console.
console-init: ## Install all frontend deps (alias for app-init)
	@echo "Installing frontend deps..."
	@cd $(WEB_DIR) && npm install

console-dev: ## Run Vite dev server for the console
	@cd $(CONSOLE_DIR) && npm run dev

console-build: $(WEB_DIR)/node_modules ## Build the console to web/console/dist
	@echo "Building console..."
	@cd $(CONSOLE_DIR) && npm run build

console-clean: ## Remove console build output
	@rm -rf $(CONSOLE_DIR)/dist

eval-parse: ## Run coordination parseMeetingReply evals against the live API (costs money, requires ANTHROPIC_API_KEY)
	@cd internal/apps/coordination/evals && go test -tags eval -v ./...

test: up ## Run tests (requires Postgres via `make up`)
	@echo "Running tests..."
	@OUTPUT=$$(go test -race -cover ./... 2>&1 | grep -v 'no such tool "covdata"'); \
	RESULT=$$?; \
	if echo "$$OUTPUT" | grep -q "^FAIL"; then \
		echo "$$OUTPUT"; \
		exit 1; \
	else \
		PASSED=$$(echo "$$OUTPUT" | grep -c "^ok"); \
		echo "✓ All $$PASSED packages passed"; \
	fi

trivia-e2e: up console-build ## Trivia chaos test: real TV/phone pages in Chrome over a faulty network (needs Node, Chrome, global playwright-core; minutes)
	go test -tags e2e -race -count=1 -timeout 15m -run TestE2EChaos -v ./internal/apps/trivia/

hopsim: ## Simulate Hoppers nights headless to tune rules, e.g. make hopsim ARGS="-fun -live -games 2000 -players 4,8,15"
	go run ./cmd/hopsim $(ARGS)

hoppers-long-test: ## The exhaustive Hoppers engine checks CI samples (every golden night, every save point; slow)
	HOPPERS_LONG_TESTS=1 go test -race -count=1 ./internal/apps/hoppers/engine/

hopcrowd: ## Play a live Hoppers game with fake phones, e.g. make hopcrowd ARGS="-game https://.../hoppers/jumping-lion -players 10 -host -session <kit_session>"
	go run ./cmd/hopcrowd $(ARGS)

lint: ## Run linters (requires golangci-lint)
	@echo "Running linters..."
	@GOBIN=$$(go env GOPATH)/bin; \
	if command -v golangci-lint > /dev/null 2>&1; then \
		golangci-lint run; \
	elif [ -x "$$GOBIN/golangci-lint" ]; then \
		"$$GOBIN/golangci-lint" run; \
	else \
		echo "golangci-lint not found. Run 'make init' to install." && exit 1; \
	fi

format: ## Format code
	@echo "Formatting code..."
	@gofmt -s -w .
	@go mod tidy

clean: ## Clean build artifacts
	@echo "Cleaning..."
	@rm -rf $(BUILD_DIR)
	@go clean

# Docker Compose targets
up: ## Start Postgres via Docker Compose
	@./scripts/dev-env.sh
	@docker compose up -d
	@echo "Waiting for Postgres..."
	@for i in $$(seq 1 30); do docker compose exec postgres pg_isready -U kit -q && exit 0; sleep 1; done; \
		echo "Postgres not ready after 30s (see: docker compose logs postgres)"; exit 1
	@echo "Postgres is ready"

down: ## Stop Docker Compose services
	@docker compose down

db: ## Connect to local Postgres
	@PGPASSWORD=kit psql -U kit -h localhost -p $${PG_PORT:-5489} kit

db-reset: ## Wipe and restart Postgres (destroys all data)
	@docker compose down -v
	@docker compose up -d
	@echo "Waiting for Postgres..."
	@sleep 2
	@docker compose exec postgres pg_isready -U kit -q --timeout=30 || (echo "Postgres not ready" && exit 1)
	@echo "Postgres reset complete"

# Development targets
TUNNEL_BIN=$(shell which cloudflared 2>/dev/null || echo /tmp/cloudflared)
APP_PORT=$(shell grep '^PORT=' .env 2>/dev/null | cut -d= -f2 || echo 8488)

run: up build ## Start Postgres, tunnel, and the app
	@if [ -f /tmp/kit-app.pid ]; then kill $$(cat /tmp/kit-app.pid) 2>/dev/null; rm -f /tmp/kit-app.pid; fi
	@if [ -f /tmp/kit-tunnel.pid ]; then kill $$(cat /tmp/kit-tunnel.pid) 2>/dev/null; rm -f /tmp/kit-tunnel.pid; fi
	@nohup $(TUNNEL_BIN) tunnel --url http://localhost:$(APP_PORT) > /tmp/kit-tunnel.log 2>&1 & echo $$! > /tmp/kit-tunnel.pid
	@URL=""; \
	for i in 1 2 3 4 5 6 7 8 9 10; do \
		URL=$$(grep -o 'https://[a-z0-9-]*\.trycloudflare\.com' /tmp/kit-tunnel.log 2>/dev/null | head -1); \
		if [ -n "$$URL" ]; then break; fi; \
		sleep 1; \
	done; \
	if [ -z "$$URL" ]; then \
		echo "⚠ Tunnel not ready — check /tmp/kit-tunnel.log"; \
	else \
		echo ""; \
		echo "══════════════════════════════════════════════════════"; \
		echo "  Slack Event URL:  $$URL/slack/events"; \
		echo "  OAuth Redirect:   $$URL/slack/oauth/callback"; \
		echo "  Install URL:      $$URL/slack/install"; \
		echo "══════════════════════════════════════════════════════"; \
		echo ""; \
	fi
	@$(BUILD_DIR)/$(BINARY_NAME) & echo $$! > /tmp/kit-app.pid; wait $$!

dev-setup: ## One-time local setup: .env, a dev workspace to sign in to, and sample data
	@./scripts/dev-env.sh
	@grep -q '^KIT_ENV=dev' .env || (echo "Your .env is missing KIT_ENV=dev. Add that line and run make dev-setup again." && exit 1)
	@$(MAKE) --no-print-directory up build
	@go run ./cmd/kit-seed

serve: build ## Build and run Kit locally, no tunnel (run make dev-setup once first)
	@$(BUILD_DIR)/$(BINARY_NAME)

stop: ## Stop the app and tunnel
	@if [ -f /tmp/kit-app.pid ]; then kill $$(cat /tmp/kit-app.pid) 2>/dev/null; rm -f /tmp/kit-app.pid; fi
	@if [ -f /tmp/kit-tunnel.pid ]; then kill $$(cat /tmp/kit-tunnel.pid) 2>/dev/null; rm -f /tmp/kit-tunnel.pid; fi
	@echo "Stopped"

restart: stop run ## Restart everything

dev: up build ## Start Postgres + hot reload (requires air) + a local sandbox runner
	@which air > /dev/null || go install github.com/cosmtrek/air@latest
	@./scripts/dev-runner.sh & runner=$$!; trap 'kill $$runner 2>/dev/null; true' EXIT INT TERM; air

# Sandbox runners (docs/agent-sandbox.md). kit-runner is the single binary
# an office machine runs; Kit serves it from /runner/kit-runner.
RUNNER_DIST_DIR=$(BUILD_DIR)/runner

runner-dist: ## Cross-compile kit-runner (linux amd64+arm64) with checksums into dist/runner; signs when KIT_RUNNER_SIGNING_KEY is set
	@./scripts/build-runner-dist.sh $(RUNNER_DIST_DIR)

runner-image: ## Build the sandbox root image tarball into dist/runner-images (needs Docker): make runner-image [IMAGE_VERSION=2026.01.01]
	@./scripts/build-runner-image.sh $(IMAGE_VERSION)

dev-runner: ## Run only the local dev sandbox runner against an already running dev Kit (make dev starts one itself)
	@./scripts/dev-runner.sh

docker-build: ## Build Docker image
	@echo "Building Docker image..."
	@docker build -t $(BINARY_NAME) .

# Wall displays
#
# The kiosk machines are configured by ~gravity/conf-kiosk ON EACH BOX, not from
# this repo -- there is nothing here to deploy to them. These targets are only
# shortcuts for the remote one-liner, so a stale screen can be refreshed without
# leaving the checkout.
#
# BOX is REQUIRED and has no default on purpose. The two boxes show completely
# different pages -- kiosk-01 is the taproom menu, laptop-02 is the conference
# display -- so a default would silently refresh the wrong screen. They have no
# DNS names either, hence the raw addresses. LAN only.
#
# kiosk-reload drives Chrome's DevTools port with Page.reload(ignoreCache): the
# Ctrl+Shift+R someone would otherwise walk over and type, after Ctrl+Alt+K to
# escape the kiosk. Restarting the browser is NOT the same -- the profile dir
# outlives the process, so the disk cache can serve the same stale page back.
KIOSK_01_HOST = gravity@192.168.50.185
LAPTOP_02_HOST = gravity@192.168.50.6

kiosk-reload: ## Hard-refresh a wall display: make kiosk-reload BOX=kiosk-01|laptop-02
	@case "$(BOX)" in \
	  kiosk-01)  host="$(KIOSK_01_HOST)" ;; \
	  laptop-02) host="$(LAPTOP_02_HOST)" ;; \
	  "") echo "BOX is required: kiosk-01 (taproom menu) or laptop-02 (conference display)" >&2; exit 2 ;; \
	  *) echo "unknown BOX=$(BOX); expected kiosk-01 or laptop-02" >&2; exit 2 ;; \
	esac; \
	ssh "$$host" kiosk-reload

# Module management
deps: ## Download dependencies
	@echo "Downloading dependencies..."
	@go mod download

tidy: ## Tidy go.mod
	@echo "Tidying go.mod..."
	@go mod tidy

init: ## Initialize development environment (install tools, download deps)
	@echo "Initializing development environment..."
	@echo "Installing golangci-lint..."
	@go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.8.0
	@echo "Downloading dependencies..."
	@go mod download
	@echo ""
	@echo "✓ Development environment initialized"

prepush: format lint renderer-typecheck build ## Quick checks before pushing: format, lint, typecheck, build. CI runs every test, and deploys only if they pass

postpull: init ## Run after pulling (install tools and download dependencies)

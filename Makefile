MISE ?= mise
GO := $(MISE) exec -- go
BINARY := bin/codex-proxy
PROXYCTL := ./scripts/proxyctl.sh
PYTHON ?= python3
MACOS_SETUP_OUTPUT ?= $(CURDIR)/dist/macos-setup

.DEFAULT_GOAL := help

# Settings given on the make command line reach proxyctl.sh under CODEX_PROXY_*
# names, so a stray PORT or DATA_DIR in your shell never moves the gateway.
ifeq ($(origin PORT),command line)
export CODEX_PROXY_PORT := $(PORT)
endif
ifeq ($(origin DATA_DIR),command line)
export CODEX_PROXY_DATA_DIR := $(DATA_DIR)
endif
ifeq ($(origin CONFIG_PATH),command line)
export CODEX_PROXY_CONFIG := $(CONFIG_PATH)
endif
ifeq ($(origin BIN_PATH),command line)
export CODEX_PROXY_BIN := $(BIN_PATH)
endif
ifeq ($(origin LOG_DIR),command line)
export CODEX_PROXY_LOG_DIR := $(LOG_DIR)
endif
ifeq ($(origin LABEL),command line)
export CODEX_PROXY_LABEL := $(LABEL)
endif

.PHONY: auth-import build clean fmt fmt-check run secret-scan test test-fixtures test-leaks test-migrations test-race test-repeat verify vet
.PHONY: help service-install service-uninstall service-enable service-disable start stop restart status logs logs-follow doctor
.PHONY: upgrade backup restore reauth models keys-issue keys-list keys-revoke usage auth-status claude-config cli config-show package-macos-setup

help: ## This list
	@awk 'BEGIN {FS = ":.*## "} /^##@/ {printf "\n%s\n", substr($$0, 5)} /^[a-zA-Z0-9_-]+:.*## / {printf "  %-18s %s\n", $$1, $$2}' $(MAKEFILE_LIST)

##@ Installation packaging (offline; does not install or start the service)
package-macos-setup: ## Assemble the Mac installer in a NEW MACOS_SETUP_OUTPUT directory
	$(PYTHON) scripts/package-macos-setup.py --output "$(MACOS_SETUP_OUTPUT)"

##@ Development
auth-import: export SUBSCRIPTION := $(SUBSCRIPTION)
auth-import: export AUTH_FILE := $(AUTH_FILE)
auth-import: ## Import a Codex login into ./data (dev; for the login service use reauth)
	@if [ -z "$$SUBSCRIPTION" ]; then echo "SUBSCRIPTION is required" >&2; exit 2; fi
	@if [ -z "$$AUTH_FILE" ]; then echo "AUTH_FILE is required" >&2; exit 2; fi
	@$(GO) run ./cmd/codex-proxy auth import --subscription "$$SUBSCRIPTION" --auth-file "$$AUTH_FILE"

build: ## Build bin/codex-proxy
	$(GO) build -trimpath -o $(BINARY).new ./cmd/codex-proxy
	mv $(BINARY).new $(BINARY)

clean: ## Remove the built binary and clear the test cache
	$(GO) clean -testcache
	rm -f $(BINARY)

# fmt rewrites sources; it is a developer convenience and never part of verify.
fmt: ## Rewrite Go sources with gofmt
	$(GO) fmt ./...

run: ## Run in the foreground with ./data and ./config.yaml (dev)
	$(GO) run ./cmd/codex-proxy serve

##@ Service: runs the gateway at every login (macOS launchd)
service-install: ## Build, install the binary, register the login service, start it
	@$(PROXYCTL) install
service-uninstall: ## Remove the login service (keeps data, config, logs, backups)
	@$(PROXYCTL) uninstall
service-enable: ## Turn start-at-login back on
	@$(PROXYCTL) enable
service-disable: ## Turn start-at-login off (the plist stays)
	@$(PROXYCTL) disable
start: ## Start the service
	@$(PROXYCTL) start
stop: ## Stop the service (it returns at next login unless service-disable)
	@$(PROXYCTL) stop
restart: ## Stop, then start (picks up config changes)
	@$(PROXYCTL) restart
status: ## Service state, port, health, providers
	@$(PROXYCTL) status
logs: ## Last 60 log lines (LINES_N=200 for more)
	@$(PROXYCTL) logs
logs-follow: ## Follow the logs live
	@FOLLOW=1 $(PROXYCTL) logs
doctor: ## Check the whole setup, including Claude Code settings
	@$(PROXYCTL) doctor

##@ Operations
upgrade: ## Build current source, back up data, swap the binary, restart
	@$(PROXYCTL) upgrade
backup: ## Back up the data dir (the service is stopped for a moment)
	@$(PROXYCTL) backup
restore: export BACKUP := $(BACKUP)
restore: export CONFIRM := $(CONFIRM)
restore: ## Restore BACKUP=<dir> CONFIRM=1 (the current data is moved aside)
	@$(PROXYCTL) restore
reauth: export SUBSCRIPTION := $(SUBSCRIPTION)
reauth: export AUTH_FILE := $(AUTH_FILE)
reauth: ## Import a Codex login: SUBSCRIPTION=pro AUTH_FILE=<file>
	@$(PROXYCTL) reauth
models: ## List the Codex model IDs the running gateway serves
	@$(PROXYCTL) models
keys-issue: export KEY_USER := $(KEY_USER)
keys-issue: export KEY_DEVICE := $(KEY_DEVICE)
keys-issue: export KEY_APP := $(KEY_APP)
keys-issue: export KEY_LABEL := $(KEY_LABEL)
keys-issue: ## Issue a client key: KEY_USER=.. KEY_DEVICE=.. (KEY_APP, KEY_LABEL optional)
	@test -n "$$KEY_USER" -a -n "$$KEY_DEVICE" || { echo "KEY_USER and KEY_DEVICE are required" >&2; exit 2; }; \
	$(PROXYCTL) cli keys issue --user "$$KEY_USER" --device "$$KEY_DEVICE" --application "$${KEY_APP:-claude-code}" $${KEY_LABEL:+--label "$$KEY_LABEL"}
keys-list: ## List client keys
	@$(PROXYCTL) cli keys list
keys-revoke: export KEY_ID := $(KEY_ID)
keys-revoke: ## Revoke a client key: KEY_ID=<id>
	@test -n "$$KEY_ID" || { echo "KEY_ID is required (see: make keys-list)" >&2; exit 2; }; \
	$(PROXYCTL) cli keys revoke --id "$$KEY_ID"
usage: ## Usage summary
	@$(PROXYCTL) cli usage summary
auth-status: ## Codex credential state
	@$(PROXYCTL) cli auth status
claude-config: ## What Claude Code needs to use this gateway
	@$(PROXYCTL) claude-config
cli: ## Run any subcommand: make cli ARGS='keys list'
	@$(PROXYCTL) cli $(ARGS)
config-show: ## The resolved service settings
	@$(PROXYCTL) config

##@ Verification (hermetic: no provider, no network; verify runs them all)
# Every target below is hermetic: no live provider, no paid request, no
# credential, no port 10001, and no source rewrite. Live acceptance stays
# outside Make (see internal/acceptance/README.md).
#
# `verify` is macOS-only and long-running: secret-scan's wrapper builds the
# scanner under the hardcoded /private/tmp and invokes plain `go`, so Go must be
# on PATH (for example an activated mise shell), and test-repeat runs the
# concurrency-sensitive packages with -race -count=50.
fmt-check: ## Fail if any Go file needs gofmt
	@out="$$(mktemp)"; trap 'rm -f "$$out"' EXIT; \
	  git ls-files -z --cached --others --exclude-standard -- '*.go' | \
	  xargs -0 $(MISE) exec -- gofmt -l >"$$out"; test ! -s "$$out"
vet: ## go vet
	$(GO) vet ./...
test: ## Unit tests
	$(GO) test -count=1 ./...
test-race: ## Unit tests with the race detector
	$(GO) test -race -count=1 ./...
test-repeat: ## 50x race runs of the concurrency-sensitive packages
	$(GO) test -race -count=50 -timeout 60m \
	  ./internal/contracts ./internal/transition ./internal/gateway \
	  ./internal/anthropictransport ./internal/httpserver ./internal/modelregistry
test-leaks: ## 20x leak and cancellation tests
	$(GO) test -count=20 \
	  ./internal/contracts ./internal/transition ./internal/gateway \
	  ./internal/anthropictransport ./internal/httpserver ./internal/phase0 \
	  -run 'Test(Leak|Convergence|Cancellation|CleanupAfterInjectedPanic|LimitListener|Idle|Downstream|ChildCleanup)'
test-migrations: ## Schema 12 migration tests
	$(GO) test -count=1 ./internal/store -run '^TestMigration12'
test-fixtures: ## Recorded-fixture tests
	$(GO) test -count=1 \
	  ./internal/phase0 ./internal/transition ./internal/gateway \
	  ./internal/anthropictransport ./internal/surface \
	  -run 'Test(ProbeGatewayItems1To12|ProbeRunAggregation|MarkerGolden|Anchor|Discovery|Summary|Relay|Adapter)'
secret-scan: ## Scan the repo for credential-shaped text
	./scripts/run-secret-scan.sh scan --repo "$$(pwd -P)"
	$(GO) test -count=1 ./internal/security -run '^Test(NoDebugSurface|SecretScannerContract)$$'
verify: ## The full hermetic gate (about 30 minutes)
	$(MAKE) fmt-check
	$(MAKE) vet
	$(MAKE) test
	$(MAKE) test-race
	$(MAKE) test-repeat
	$(MAKE) test-leaks
	$(MAKE) test-migrations
	$(MAKE) test-fixtures
	$(MAKE) secret-scan
	git diff --check

MISE ?= mise
GO := $(MISE) exec -- go
BINARY := bin/codex-proxy

.PHONY: auth-import build clean fmt fmt-check run secret-scan test test-fixtures test-leaks test-migrations test-race test-repeat verify vet

auth-import: export SUBSCRIPTION := $(SUBSCRIPTION)
auth-import: export AUTH_FILE := $(AUTH_FILE)
auth-import:
	@if [ -z "$$SUBSCRIPTION" ]; then echo "SUBSCRIPTION is required" >&2; exit 2; fi
	@if [ -z "$$AUTH_FILE" ]; then echo "AUTH_FILE is required" >&2; exit 2; fi
	@$(GO) run ./cmd/codex-proxy auth import --subscription "$$SUBSCRIPTION" --auth-file "$$AUTH_FILE"

build:
	$(GO) build -trimpath -o $(BINARY) ./cmd/codex-proxy

clean:
	$(GO) clean -testcache
	rm -f $(BINARY)

# fmt rewrites sources; it is a developer convenience and never part of verify.
fmt:
	$(GO) fmt ./...

run:
	$(GO) run ./cmd/codex-proxy serve

# Every target below is hermetic: no live provider, no paid request, no
# credential, no port 10001, and no source rewrite. Live acceptance stays
# outside Make (see internal/acceptance/README.md).
#
# `verify` is macOS-only and long-running: secret-scan's wrapper builds the
# scanner under the hardcoded /private/tmp and invokes plain `go`, so Go must be
# on PATH (for example an activated mise shell), and test-repeat runs the
# concurrency-sensitive packages with -race -count=50.
fmt-check:
	@out="$$(mktemp)"; trap 'rm -f "$$out"' EXIT; \
	  git ls-files -z --cached --others --exclude-standard -- '*.go' | \
	  xargs -0 $(MISE) exec -- gofmt -l >"$$out"; test ! -s "$$out"
vet:
	$(GO) vet ./...
test:
	$(GO) test -count=1 ./...
test-race:
	$(GO) test -race -count=1 ./...
test-repeat:
	$(GO) test -race -count=50 -timeout 60m \
	  ./internal/contracts ./internal/transition ./internal/gateway \
	  ./internal/anthropictransport ./internal/httpserver ./internal/modelregistry
test-leaks:
	$(GO) test -count=20 \
	  ./internal/contracts ./internal/transition ./internal/gateway \
	  ./internal/anthropictransport ./internal/httpserver ./internal/phase0 \
	  -run 'Test(Leak|Convergence|Cancellation|CleanupAfterInjectedPanic|LimitListener|Idle|Downstream|ChildCleanup)'
test-migrations:
	$(GO) test -count=1 ./internal/store -run '^TestMigration12'
test-fixtures:
	$(GO) test -count=1 \
	  ./internal/phase0 ./internal/transition ./internal/gateway \
	  ./internal/anthropictransport ./internal/surface \
	  -run 'Test(ProbeGatewayItems1To12|ProbeRunAggregation|MarkerGolden|Anchor|Discovery|Summary|Relay|Adapter)'
secret-scan:
	./scripts/run-secret-scan.sh scan --repo "$$(pwd -P)"
	$(GO) test -count=1 ./internal/security -run '^Test(NoDebugSurface|SecretScannerContract)$$'
verify:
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

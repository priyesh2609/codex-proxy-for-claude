MISE ?= mise
GO := $(MISE) exec -- go
BINARY := bin/codex-proxy

.PHONY: auth-import build clean fmt run test test-race vet verify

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

fmt:
	$(GO) fmt ./...

run:
	$(GO) run ./cmd/codex-proxy serve

test:
	$(GO) test ./...

test-race:
	$(GO) test -race ./...

vet:
	$(GO) vet ./...

verify: fmt vet test

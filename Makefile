MISE ?= mise
GO := $(MISE) exec -- go
BINARY := bin/codex-proxy

.PHONY: build clean fmt run test test-race vet verify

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

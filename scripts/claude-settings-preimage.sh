#!/bin/bash
# Thin argv-preserving wrapper around the Go helper. Build the helper first:
#   mise exec -- go build -trimpath -o bin/claude-settings-preimage ./cmd/claude-settings-preimage
# Every safety check lives in the Go command; this wrapper only execs it.
set -euo pipefail
exec "$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd -P)/bin/claude-settings-preimage" "$@"

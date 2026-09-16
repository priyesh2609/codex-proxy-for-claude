# Owner-decision addendum

This addendum records the approved 2026-09-17 overrides to the verbatim
TypeScript-oriented design and Phase 0–7 documents frozen beside it. Owner
decisions take precedence; behavior not changed here remains binding.

The adjacent `SHA256SUMS` records the SHA-256 source hashes. Every listed
file was copied verbatim from
`/Users/ppatel/personal/copilot-sdk-proxy/docs/superpowers` on 2026-09-17.

## Runtime and repository

- Implement in Go 1.25.14 using module/repository identity
  `codex-proxy-for-claude` and binary identity `codex-proxy`.
- Prefer the standard-library HTTP server and `database/sql` with
  `modernc.org/sqlite`.
- Default to loopback `127.0.0.1:10001`.
- Keep the exact operational routes `/health`, `/ready`, and
  `/providers/auth`; do not substitute `healthz` or `readyz` aliases.
- Keep configuration behavior complete and strict. Unknown or discarded keys
  are errors rather than silently ignored fields.
- Replace TypeScript classes and runtime machinery with idiomatic Go
  interfaces and tests without changing externally observable behavior.

## Credentials and transport

- Replace per-subscription `CODEX_HOME` copies and SDK login/logout with an
  import-only custom credential store.
- Store imported ChatGPT credentials as AES-256-GCM encrypted SQLite rows.
  Store the independent 32-byte encryption key at
  `$DATA_DIR/credentials.key` with mode 0600.
- Existing encrypted rows with a missing or wrong key fail closed.
- Treat source auth files as read-only inputs: never copy, modify, delete,
  log, or commit them.
- Implement OAuth refresh directly in Go. The inference hot path uses direct
  HTTPS/SSE and never invokes `codex exec`, starts a Codex thread, or falls
  back to an API key.

## Topology and scope

- Subscription names remain exactly `pro` and `enterprise`; upstream account
  metadata for Enterprise may report plan `business`.
- `/ready` returns 503 until at least one subscription status is `ok`.
- Do not ship Docker, deployment infrastructure, the OpenAI surface, weighted
  SWRR, key-pin enforcement, a quota portal, debug body capture, live tail, or
  proxy-triggered OAuth login in v1.
- Phase 0 live capture and all secret-bearing acceptance stay with the primary
  controller. Task 1 performs no live network or auth-file access. The
  illustrative `gpt-5.5` config targets remain placeholders until Task 2
  freezes the Pro and Enterprise model IDs.

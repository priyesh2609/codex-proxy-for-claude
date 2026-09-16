# Codex Proxy for Claude — Approved Go Execution Plan

**Approved:** 2026-09-17
**Implementation root:** `/Users/ppatel/personal/codex-proxy-for-claude`
**Binding design source:** `/Users/ppatel/personal/copilot-sdk-proxy/docs/superpowers/specs/2026-09-16-codex-sdk-proxy-design.md`
**Binding phase-plan source:** `/Users/ppatel/personal/copilot-sdk-proxy/docs/superpowers/plans/2026-09-16-codex-proxy-*.md`

## Authority and Global Constraints

The authority order is: owner decisions in the approving conversation; final design specification; latest reviewed Phase 0–7 documents; selectively reused patterns from `copilot-sdk-proxy`. The TypeScript-specific implementation choices in the source documents are replaced by Go 1.25.14, while their externally observable behavior remains binding.

- Build a local-only Go binary named `codex-proxy`, listening on `127.0.0.1:10001` by default.
- The hot path speaks direct HTTPS/SSE to the Codex Responses backend. It never calls `codex exec`, starts a Codex thread, or uses an API-key fallback.
- Topology names are exactly `pro` and `enterprise`; Enterprise may report upstream plan `business`.
- Store imported ChatGPT credentials in a custom SQLite database encrypted with AES-256-GCM. The 32-byte key lives in `$DATA_DIR/credentials.key` at mode 0600. Existing encrypted rows plus a missing/wrong key fail closed.
- Source auth files are read-only inputs and are never copied, modified, deleted, logged, or committed.
- Data-plane keys begin with `cdx_`; store only SHA-256 hashes and show plaintext once.
- `/s/pro/anthropic` and `/s/enterprise/anthropic` are hard pins. Bare `/anthropic` alias `gpt` uses Pro primary and Enterprise standby.
- Thinking continuity, account headers, tokens, cached request bodies, and affinity never cross subscriptions.
- No Docker, deployment infrastructure, OpenAI surface, weighted SWRR, key-pin enforcement, quota portal, debug body capture, live tail, or proxy-triggered OAuth login in v1.
- Use strict TDD for implementation behavior. CI and repeated tests are hermetic; live calls are manual acceptance only.
- Never log bearer/access/refresh/ID tokens, account IDs, encrypted reasoning, plaintext `cdx_` keys, or raw auth-file contents.

## Task 1: Freeze inputs and bootstrap the Go repository

- [ ] Copy the approved spec and all reviewed phase documents verbatim under `docs/upstream/`.
- [ ] Record SHA-256 source hashes and the Go/custom-credential owner overrides in an addendum.
- [ ] Configure mise Go 1.25.14, the Go module, Make targets, base CLI, config example, and operator-safe `.gitignore`.
- [ ] Add initial tests for binary identity, strict configuration, health/readiness, graceful lifecycle, request IDs, body limits, and SQLite migrations.

## Task 2: Execute Phase 0 and freeze the real wire contract

- [ ] Import the Pro and Enterprise auth inputs through a temporary read-only probe without persisting secrets in the repository.
- [ ] Capture two turns per subscription with exact request URL, load-bearing header names, request shape, SSE frames, model catalog, usage, reasoning continuity, and refresh behavior.
- [ ] Redact all checked-in fixtures; retain any unreduced diagnostic material only under ignored `$DATA_DIR` paths.
- [ ] Produce `docs/PHASE0-GO-NO-GO.md`, per-subscription fixtures, and tokenizer decision. Stop only if direct HTTP Responses is infeasible.

## Task 3: Implement encrypted credentials, refresh, and client keys

- [ ] Test-first AES-256-GCM credential persistence with subscription/schema AAD, strict key-file modes, duplicate-account rejection, atomic imports, and fail-closed startup.
- [ ] Implement direct OAuth refresh with per-subscription singleflight, refresh-token rotation, one 401 refresh-and-retry, and isolated `needs-reauth` state.
- [ ] Implement `make auth-import SUBSCRIPTION=... AUTH_FILE=...`, masked status output, and a safe live probe.
- [ ] Implement issue/list/revoke/lookup for hashed `cdx_` data-plane keys and HTTP authentication middleware.

## Task 4: Implement isolated upstream transport and catalog

- [ ] Build one immutable HTTP identity/client state per subscription using only Phase 0 URL/header facts.
- [ ] Implement bounded SSE parsing, cancellation, error classification, catalog isolation, boot probes, and optional keepalive.
- [ ] Prove Pro credentials and account metadata cannot appear on Enterprise requests and vice versa.

## Task 5: Implement canonical translation and continuity

- [ ] Implement the canonical request/event/usage model and strict Anthropic request parsing.
- [ ] Translate system/text/images/tools/tool results/thinking/effort to the frozen Responses shape and back to Anthropic streaming/non-streaming responses.
- [ ] Implement subscription-bound HMAC signatures, in-memory TTL SigStore, prefix-stable cache keys, usage normalization, token counting, and `[1m]` scaling.
- [ ] Ensure a signature from one subscription never attaches encrypted content on the other, even on an explicit pin.

## Task 6: Implement routing and the Anthropic HTTP surface

- [ ] Implement alias resolution, path pins, per-target breakers, even-pick, weight-zero standby, session affinity, and one-request overflow retry.
- [ ] Mount models, model lookup, count_tokens, streaming Messages, and buffered Messages on bare and pinned Anthropic prefixes.
- [ ] Rebuild PipelineContext, cache key, and translated request whenever overflow changes subscription.
- [ ] Implement native Anthropic errors, 499 cancellation without breaker strike, image error pass-through, and context-overflow preservation.

## Task 7: Implement rate limits, metering, logs, and operator CLI

- [ ] Implement independent global/per-subscription concurrency and RPM limits; local exhaustion makes an overflow target ineligible without striking its provider breaker.
- [ ] Persist sanitized request logs and provider usage by subscription/model; never persist forbidden secrets or raw bodies.
- [ ] Implement health/readiness/auth snapshots, key commands, auth import/status, subscription health, and usage summary with cache-hit ratios.

## Task 8: Connect Claude Code and document operations

- [ ] Document setup, imports, key creation, server startup, pinned Pro/Enterprise profiles, overflow, cache behavior, refresh recovery, and troubleshooting.
- [ ] Validate command-scoped Claude Code CLI and Claude Agent SDK configuration without changing global settings.
- [ ] Document all deferred features rather than implementing them.

## Task 9: Complete verification and acceptance

- [ ] Run formatting, vet/static analysis, unit, contract, integration, race, malformed-SSE, cancellation, leak, security, and repeated concurrency checks.
- [ ] Run full live regression and debugging against Pro.
- [ ] Limit Enterprise inference to its Phase 0 trace, one final pinned tool/thinking smoke, and one forced overflow confirmation; use non-inference probes where possible.
- [ ] Scan tracked files and logs for secret material.
- [ ] Obtain task-level and final independent code review, fix all critical/important findings, and leave the branch locally committed without pushing.

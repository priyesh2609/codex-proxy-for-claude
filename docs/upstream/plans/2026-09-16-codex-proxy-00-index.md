# Codex SDK Proxy — Implementation Plan Index

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement **one phase at a time**. Do not start until the owner approves this index **and** every phase document. Do **not** implement inside `copilot-sdk-proxy`. Create a **new** TypeScript repository after approval.

**Goal:** Ship a protocol proxy so Claude Code talks Anthropic HTTP to ChatGPT Pro + Enterprise (Codex Responses), without `codex exec` on the hot path.

**Architecture:** Single Node 22 process (`codex-proxy`). Hono HTTP. libsql SQLite. Two isolated `CODEX_HOME`s. Translate Anthropic Messages ↔ Codex-shaped Responses. Dual-account pin (`/s/{sub}`) and optional overflow alias.

**Tech Stack:** TypeScript ESM, pnpm, Hono, libsql, Vitest, zod, `@openai/codex-sdk` **auth-only**.

**Spec:** [../specs/2026-09-16-codex-sdk-proxy-design.md](../specs/2026-09-16-codex-sdk-proxy-design.md)  
**Classification:** [../2026-09-16-codex-sdk-proxy-feature-classification.md](../2026-09-16-codex-sdk-proxy-feature-classification.md)  
**Review criteria:** [../SPEC-AND-PLAN-REVIEW-CRITERIA.md](../SPEC-AND-PLAN-REVIEW-CRITERIA.md)

## Global Constraints

- Product shape **A** only: protocol proxy. Never `startThread()` / `run()` / `runStreamed()` / `codex exec` on inference.
- `@openai/codex-sdk` imported only from `src/provider/codex/auth.ts` (and its tests).
- v1 topology names: subscriptions `pro` and `enterprise`. Key prefix `cdx_`. Port default `10001`.
- No GitHub Copilot. No Gemini. No compressor. No `api.openai.com` API-key fallback.
- Example `config.yaml` lists **every** v1 key (must and should). Discarded llm-gateway keys must not appear.
- CI: no live ChatGPT. Fixtures under `fixtures/codex/{pro,enterprise}/`.
- One integration branch; sequential merges. Do not merge concurrent agents onto a shared branch.
- New repo layout below — **not** Go paths from `copilot-sdk-proxy`.

## Phase documents (execute in order)

| Phase | Doc | Leaves working | Depends on |
|---|---|---|---|
| 0 | [2026-09-16-codex-proxy-phase-0-spike.md](./2026-09-16-codex-proxy-phase-0-spike.md) | Frozen fixtures + go/no-go note | Owner ToS yes |
| 1 | [2026-09-16-codex-proxy-phase-1-foundation.md](./2026-09-16-codex-proxy-phase-1-foundation.md) | `codex-proxy serve` + `/health` + config + empty store | Phase 0 go |
| 2 | [2026-09-16-codex-proxy-phase-2-keys.md](./2026-09-16-codex-proxy-phase-2-keys.md) | Issue/list/revoke `cdx_` + 401 middleware | Phase 1 |
| 3 | [2026-09-16-codex-proxy-phase-3-auth-transport.md](./2026-09-16-codex-proxy-phase-3-auth-transport.md) | Two `CODEX_HOME`s, login/logout, fixture transport, header isolation | Phase 1; Phase 0 fixtures |
| 4 | [2026-09-16-codex-proxy-phase-4-translate.md](./2026-09-16-codex-proxy-phase-4-translate.md) | Anthropic ↔ Responses IR, SigStore, cache math, count_tokens | Phase 1 types |
| 5 | [2026-09-16-codex-proxy-phase-5-surface-router.md](./2026-09-16-codex-proxy-phase-5-surface-router.md) | `/anthropic` + `/s/{sub}`, breaker, overflow affinity, models/`[1m]` | 2+3+4 |
| 6 | [2026-09-16-codex-proxy-phase-6-meter-cli.md](./2026-09-16-codex-proxy-phase-6-meter-cli.md) | usage_records, request_log, RPM, `usage summary`, health CLI | Phase 5 |
| 7 | [2026-09-16-codex-proxy-phase-7-connect.md](./2026-09-16-codex-proxy-phase-7-connect.md) | README two profiles + overflow; Docker should-have; deferred belt | Phase 6 |

Phases 2 and 3 may proceed in **parallel after Phase 1** on **separate branches**, then merge 3 before 5. Phase 4 may start after Phase 1 once fixture JSON schema from Phase 0 exists.

## New repository file tree (locked)

```
codex-sdk-proxy/
  package.json
  pnpm-lock.yaml
  tsconfig.json
  vitest.config.ts
  config.yaml                 # complete example (spec §7)
  README.md
  src/
    cli.ts
    index.ts
    canonical/types.ts
    config/schema.ts
    config/load.ts
    config/duration.ts
    store/db.ts
    store/migrate.ts
    http/app.ts
    http/middleware.ts
    keys/service.ts
    keys/middleware.ts
    provider/codex/auth.ts
    provider/codex/session.ts
    provider/codex/catalog.ts
    provider/codex/transport.ts
    provider/codex/health.ts
    provider/codex/httpClient.ts
    provider/codex/fixtures.ts
    translate/pipeline.ts
    translate/sigstore.ts
    translate/tokenizer.ts
    translate/usage.ts
    translate/tools.ts
    router/resolve.ts
    router/breaker.ts
    router/affinity.ts
    surface/anthropic/routes.ts
    surface/anthropic/errors.ts
    meter/record.ts
    meter/ratelimit.ts
  tests/
    config.test.ts
    store.test.ts
    keys.test.ts
    health.test.ts
    auth.homes.test.ts
    transport.headers.test.ts
    translate.pipeline.test.ts
    translate.cache.test.ts
    translate.usage.test.ts
    router.pin.test.ts
    surface.messages.test.ts
    surface.models.test.ts
    meter.test.ts
    cli.usage.test.ts
  fixtures/codex/
    pro/
    enterprise/
    SCHEMA.md
    tokenizer.json            # committed in Phase 0 (`o200k_match` | `unscaled_local`)
```

## Shared types (all later phases consume these exact names)

Defined in Phase 1 `src/canonical/types.ts`. Later plans must not rename them.

```ts
export type SubscriptionName = "pro" | "enterprise";
export type Effort = "none" | "low" | "medium" | "high" | "xhigh" | "max";
export type AuthStatus = "pending" | "ok" | "needs-reauth" | "unknown";
export type ToolChoice = "auto" | "none" | "required" | { name: string };
export type LogOrigin = "client" | "gateway" | "provider";

export interface PipelineContext {
  subscription: SubscriptionName;
  keyId: string;
  dropContinuity: boolean;
  promptCacheKey: string;
}

export interface CanonicalRequest {
  model: string;
  stream: boolean;
  system: string;
  messages: CanonicalMessage[];
  tools: CanonicalTool[];
  toolChoice: ToolChoice;
  maxTokens?: number;
  effort?: Effort;
  sessionId?: string;
  parallelToolCalls: boolean;
}

export interface CanonicalUsage {
  inputTokens: number;
  outputTokens: number;
  cacheReadTokens: number;
  cacheWriteTokens: number;
  reasoningTokens: number;
}

export type TargetId = `${SubscriptionName}:${string}`;

export type SseFrame = { event: string | null; data: string }; // Phase 0 SCHEMA.md

export type CanonicalEvent =
  | { kind: "message_start"; id: string; model: string }
  | { kind: "content_block_start"; index: number; block: unknown }
  | { kind: "content_block_delta"; index: number; delta: unknown }
  | { kind: "content_block_stop"; index: number }
  | { kind: "message_delta"; stopReason?: "end_turn" | "max_tokens" | "tool_use"; usage?: CanonicalUsage }
  | { kind: "message_stop" }
  | { kind: "error"; type: string; message: string };

export type ProviderUsage = {
  input_tokens: number;
  output_tokens?: number;
  cached_tokens?: number;
  cache_write_tokens?: number;
};
```

## Should-have (Phase 7 or later — do not block v1)

Weighted SWRR, per-key `pin_subscription`, OpenAI surface, remaining-quota portal, `prompt_cache_options.ttl`, denylist enforcement beyond empty list, body-capture debug, live tail, Docker, `--strict-plan`.

## Owner checklist before Phase 0

Copied from spec §17: ToS go; shared `cdx_` key allowed; overflow primary = Pro.

## Owner checklist after Phase 0, before Phase 1 merge

Frozen Responses URL + load-bearing header **names**; frozen `store` / `include` / `summary`; tokenizer id **or** count_tokens fallback; **model ids actually present** on Pro and on Enterprise (do not assume both are `gpt-5.5`). Live Claude Code gate remains Phase 7.

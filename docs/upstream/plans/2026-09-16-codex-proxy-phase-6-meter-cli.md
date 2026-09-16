# Codex Proxy Phase 6 — Meter, Logs, Operator CLI

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Persist usage and request logs split by subscription; enforce per-sub RPM/concurrency; operator CLI shows both accounts and cache-hit ratio.

**Architecture:** After a forward that produced provider usage, write `usage_records` asynchronously. `request_log` always (except health). Rate limiter sits in front of transport.

**Tech Stack:** Phases 1–5.

**Spec:** [../specs/2026-09-16-codex-sdk-proxy-design.md](../specs/2026-09-16-codex-sdk-proxy-design.md) §6.10–6.12, §11.

## Global Constraints

- Not metered: 401/403/404 before forward, 499, `needs-reauth`.
- `request_log` deny-list: no bearer, no `encrypted_content`, no `thinking.signature`, no raw bodies.
- Body-capture debug is **deferred** (Phase 7 should-have).
- Global token `budget` YAML exists but amount 0 = off (leave unused in v1).

---

## File Structure

- Create: `src/meter/record.ts`, `src/meter/ratelimit.ts`
- Modify: `src/surface/anthropic/routes.ts`, `src/cli.ts`
- Test: `tests/meter.test.ts`, `tests/cli.usage.test.ts`

---

### Task 1: Rate limit per subscription

**Files:**
- Create: `src/meter/ratelimit.ts`
- Test: `tests/meter.test.ts`

**Interfaces:**
- Consumes: `AppConfig.settings.rate_limits` plus per-sub `concurrency_limit` / `rpm_limit`
- Produces:
```ts
export function available(name: SubscriptionName, cfg: AppConfig): boolean // peek; does not consume a slot
export function acquire(name: SubscriptionName, cfg: AppConfig): { ok: true } | { ok: false; status: 429; retryAfterSec: number }
export function release(name: SubscriptionName): void
export function reset(): void // test-only: drop concurrency slots and RPM windows so whole-file `vitest run` is isolated
```

`available` is `isEligible`. `acquire` only the **chosen** subscription after `resolveRoute`. On in-request overflow retry (Phase 5 Task 3): `release(failedSub)` **before** the second POST. Also enforce `settings.rate_limits.global_concurrency` / `global_rpm` (0 = unlimited).

- [ ] **Step 1: Write the failing test**

```ts
import { describe, it, expect, beforeEach } from "vitest";
import { acquire, available, release, reset } from "../src/meter/ratelimit.js";

beforeEach(() => reset());

const cfg = {
  subscriptions: [
    { name: "pro", concurrency_limit: 1, rpm_limit: 0 },
    { name: "enterprise", concurrency_limit: 0, rpm_limit: 0 },
  ],
} as AppConfig;

it("pro concurrency 1 rejects a second in-flight acquire", () => {
  expect(acquire("pro", cfg).ok).toBe(true);
  expect(acquire("pro", cfg).ok).toBe(false);
  expect(acquire("enterprise", cfg).ok).toBe(true);
  release("pro");
  expect(acquire("pro", cfg).ok).toBe(true);
});

it("overflow treats local acquire-fail as ineligible without striking ChatGPT breaker", () => {
  const cfgFull = {
    subscriptions: [
      { name: "pro", concurrency_limit: 1, rpm_limit: 0 },
      { name: "enterprise", concurrency_limit: 0, rpm_limit: 0 },
    ],
    aliases: { gpt: { targets: [{ target: "pro:gpt-5.5", weight: 1 }, { target: "enterprise:gpt-5.5", weight: 0 }] } },
  } as AppConfig;
  const breaker = new Breaker();
  expect(acquire("pro", cfgFull).ok).toBe(true);
  expect(available("pro", cfgFull)).toBe(false);
  expect(available("enterprise", cfgFull)).toBe(true);
  const r = resolveRoute({
    alias: "gpt",
    surface: "anthropic",
    catalog: () => new Set(["gpt-5.5"]),
    breaker,
    affinity: new Affinity(60_000),
    authStatus: () => "ok",
    isEligible: (n) => available(n, cfgFull),
    cfg: cfgFull,
  });
  expect("subscription" in r && r.subscription === "enterprise").toBe(true);
  expect(breaker.strikeCount ?? 0).toBe(0);
});

it("global_concurrency 1 blocks a second acquire across subscriptions", () => {
  const cfg = { settings: { rate_limits: { global_concurrency: 1, global_rpm: 0 } }, subscriptions: [
    { name: "pro", concurrency_limit: 0, rpm_limit: 0 },
    { name: "enterprise", concurrency_limit: 0, rpm_limit: 0 },
  ] } as AppConfig;
  expect(acquire("pro", cfg).ok).toBe(true);
  expect(acquire("enterprise", cfg).ok).toBe(false);
});

it("global_rpm 1 rejects a second acquire in the same window after release", () => {
  const cfg = { settings: { rate_limits: { global_concurrency: 0, global_rpm: 1 } }, subscriptions: [
    { name: "pro", concurrency_limit: 0, rpm_limit: 0 },
    { name: "enterprise", concurrency_limit: 0, rpm_limit: 0 },
  ] } as AppConfig;
  expect(acquire("pro", cfg).ok).toBe(true);
  release("pro");
  expect(acquire("enterprise", cfg).ok).toBe(false);
});
```

HTTP harness in **this file** (copy Phase 5 fixture shape; do not import identifiers from `surface.messages.test.ts`):

```ts
const store = await openStore(mkdtempSync(join(tmpdir(), "cdx-s6-")));
const issued = await issueKey(store, { user: "u", device: "d", application: "claude-code" });
const headers = { "x-api-key": issued.token, "content-type": "application/json", "anthropic-version": "2023-06-01" };
const hiBody = JSON.stringify({ model: "gpt", messages: [{ role: "user", content: "hi" }] });
const streamBody = hiBody;
const breaker = new Breaker({ breaker_strike_threshold: 5 });
const affinity = new Affinity(60_000);
const sigStore = new SigStore(60_000);
const hmacKey = Buffer.alloc(32, 3);
const catalogLive = {
  pro: [{ id: "gpt-5.5", maxContextTokens: 272_000, maxInputTokens: 272_000, maxOutputTokens: 16_384 }],
  enterprise: [{ id: "gpt-5.5", maxContextTokens: 272_000, maxInputTokens: 272_000, maxOutputTokens: 16_384 }],
};
function fixtureSse(name: SubscriptionName): Response {
  const sse = JSON.parse(readFileSync(`fixtures/codex/${name}/responses-turn1.http.json`, "utf8")).sse as SseFrame[];
  const body = sse.map((f) => `${f.event ? `event: ${f.event}\n` : ""}data: ${f.data}\n\n`).join("");
  return new Response(body, { headers: { "content-type": "text/event-stream" } });
}
seedToken("pro", "tok_pro");
seedToken("enterprise", "tok_ent");
setStatus("pro", "ok");
setStatus("enterprise", "ok");
const cfgHttp = {
  subscriptions: [
    { name: "pro", concurrency_limit: 0, rpm_limit: 0 },
    { name: "enterprise", concurrency_limit: 0, rpm_limit: 0 },
  ],
  aliases: {
    gpt: { targets: [{ target: "pro:gpt-5.5", weight: 1 }, { target: "enterprise:gpt-5.5", weight: 0 }] },
    "gpt-pro": { targets: [{ target: "pro:gpt-5.5", weight: 1 }] },
    "gpt-ent": { targets: [{ target: "enterprise:gpt-5.5", weight: 1 }] },
  },
} as AppConfig;
let fetchImpl: typeof fetch = async () => fixtureSse("pro");
const app = createApp({ store, fetchImpl: (...args) => fetchImpl(...args), breaker, affinity, sigStore, hmacKey, cfg: cfgHttp, catalogLive });
```

Plus HTTP wiring tests (pass `cfgFull` into **createApp**, same `catalogLive` as this harness, `seedToken("enterprise","tok_ent")`):

```ts
it("pin path available false is 429 Retry-After with no upstream and no breaker strike", async () => {
  let n = 0;
  const fetchImpl: typeof fetch = async () => { n++; return fixtureSse("pro"); };
  const cfgFull = {
    subscriptions: [{ name: "pro", concurrency_limit: 1, rpm_limit: 0 }, { name: "enterprise", concurrency_limit: 0, rpm_limit: 0 }],
    aliases: { gpt: { targets: [{ target: "pro:gpt-5.5", weight: 1 }, { target: "enterprise:gpt-5.5", weight: 0 }] }, "gpt-pro": { targets: [{ target: "pro:gpt-5.5", weight: 1 }] } },
  } as AppConfig;
  expect(acquire("pro", cfgFull).ok).toBe(true);
  const appPin = createApp({ store, fetchImpl, breaker, affinity, sigStore, hmacKey, cfg: cfgFull, catalogLive });
  const strikes = breaker.strikeCount;
  const res = await appPin.request("/s/pro/anthropic/v1/messages", { method: "POST", headers, body: hiBody });
  expect(res.status).toBe(429);
  expect(res.headers.get("retry-after")).toBeTruthy();
  expect(n).toBe(0);
  expect(breaker.strikeCount).toBe(strikes);
});

it("overflow acquire-fail on chosen sub retries sibling instead of returning 429", async () => {
  const cfgFull = {
    subscriptions: [{ name: "pro", concurrency_limit: 1, rpm_limit: 0 }, { name: "enterprise", concurrency_limit: 0, rpm_limit: 0 }],
    aliases: { gpt: { targets: [{ target: "pro:gpt-5.5", weight: 1 }, { target: "enterprise:gpt-5.5", weight: 0 }] } },
  } as AppConfig;
  expect(acquire("pro", cfgFull).ok).toBe(true);
  seedToken("enterprise", "tok_ent");
  const hmac = mintHmac("pro", "enc-blob", hmacKey);
  sigStore.put(hmac, { subscription: "pro", encrypted: "enc-blob" });
  let n = 0;
  const auths: string[] = [];
  const bodies: string[] = [];
  const fetchImpl: typeof fetch = async (_i, init) => {
    n++;
    auths.push(new Headers(init?.headers).get("authorization") ?? "");
    bodies.push(String(init?.body ?? "{}"));
    return fixtureSse("enterprise");
  };
  const appOv = createApp({ store, fetchImpl, breaker, affinity, sigStore, hmacKey, cfg: cfgFull, catalogLive });
  const thinkingBody = JSON.stringify({
    model: "gpt",
    messages: [
      { role: "user", content: "hi" },
      { role: "assistant", content: [{ type: "thinking", thinking: "sum", signature: hmac }] },
      { role: "user", content: "again" },
    ],
  });
  const res = await appOv.request("/anthropic/v1/messages", {
    method: "POST",
    headers: { ...headers, "x-claude-code-session-id": "s1" },
    body: thinkingBody,
  });
  expect(res.status).toBe(200);
  expect(n).toBe(1);
  expect(auths.join()).toContain("tok_ent");
  expect(bodies[0]).not.toContain("enc-blob");
  expect(bodies[0]).not.toContain("encrypted_content");
  expect(breaker.strikeCount).toBe(0);
});
```

- [ ] **Step 2: Run** `pnpm exec vitest run tests/meter.test.ts` — FAIL

- [ ] **Step 3: Implement** independent counters keyed by `SubscriptionName` plus globals. `0` = unlimited. Wire `isEligible: (name) => available(name, cfg)` into Phase 5 `resolveRoute`. After `resolveRoute` returns a target, `acquire(thatSub)` once. **If `acquire(chosen)` is `ok:false` on an overflow alias: do not return HTTP 429** — `resolveRoute` again with `isEligible: available`. **Only the pin path** maps acquire-fail / `available===false` to HTTP 429 + `Retry-After`, no upstream, no breaker. Call `release` in `finally` after the upstream stream ends (including abort). On overflow retry: `release(failedSub)` before the second POST. Acquire-fail overflow retry must match Phase 5's 429 retry: `dropContinuity=true`, rebuild `promptCacheKey` for the new sub, **re-run** `anthropicToResponses`, then POST. Wiring `isEligible` on the first resolve is not enough — a reused Pro `responsesBody` attaches Pro `encrypted_content` to Enterprise.

- [ ] **Step 4: PASS + commit** `feat: per-subscription rpm and concurrency limits`

---

### Task 2: usage_records + request_log

**Files:**
- Create: `src/meter/record.ts`
- Test: `tests/meter.test.ts`

**Interfaces:**
```ts
export function recordUsage(store: Store, row: {
  requestId: string; subscription: SubscriptionName; user: string; device: string; application: string;
  surface: "anthropic"; requestedModel: string; actualModel: string; usage: CanonicalUsage;
  ttftMs?: number; status: string;
}): void // INSERT completes before return on **this** store

export function recordLog(store: Store, row: {
  requestId: string; subscription?: SubscriptionName; sessionId?: string; promptCacheKey?: string;
  cacheReadTokens?: number; cacheWriteTokens?: number; affinityTarget?: TargetId | null;
  origin: LogOrigin; status: number; errorType?: string;
  incomingEndpoint: string; upstreamEndpoint?: string;
}): void // INSERT completes before return on **this** store; tests SELECT on the next line
```
Do **not** keep a module-global Store. Routes call `recordUsage(c.get("store"), …)` / `recordLog(c.get("store"), …)`. CLI tests pass the same `store` into `recordUsage` and `main({ store })`.

- [ ] **Step 1: Failing tests**

```ts
it("does not meter 499 or pre-forward 401", async () => {
  const before = Number((await store.get("SELECT COUNT(*) AS n FROM usage_records")).n);
  const ac = new AbortController();
  const p = app.request("/anthropic/v1/messages", { method: "POST", headers, body: streamBody, signal: ac.signal });
  ac.abort();
  expect((await p).status).toBe(499);
  const unauth = await app.request("/anthropic/v1/messages", { method: "POST", headers: { "content-type": "application/json" }, body: hiBody });
  expect(unauth.status).toBe(401);
  const after = Number((await store.get("SELECT COUNT(*) AS n FROM usage_records")).n);
  expect(after).toBe(before);
});
it("meters stream usage with subscription=enterprise", async () => {
  const res = await app.request("/s/enterprise/anthropic/v1/messages", { method: "POST", headers, body: hiBody });
  expect(res.status).toBe(200);
  const row = await store.get("SELECT * FROM usage_records ORDER BY rowid DESC LIMIT 1");
  expect(row.subscription).toBe("enterprise");
  expect(Number(row.input_tokens)).toBeGreaterThan(0);
  expect(row.actual_model).toBeTruthy();
});
it("request_log row has no secret columns and has endpoint fields", async () => {
  await app.request("/anthropic/v1/messages", { method: "POST", headers, body: hiBody });
  const row = await store.get("SELECT * FROM request_log ORDER BY rowid DESC LIMIT 1");
  expect(Object.keys(row)).toEqual(expect.arrayContaining(["incoming_endpoint", "upstream_endpoint"]));
  expect(Object.keys(row)).not.toEqual(expect.arrayContaining(["authorization", "encrypted_content", "thinking_signature"]));
  expect(JSON.stringify(row)).not.toMatch(/Bearer |encrypted_content|thinking\.signature/);
});
```

- [ ] **Step 2: Implement inserts that complete before return (not fire-and-forget relative to the test's next SELECT). Failures WARN; do not fail the client.

- [ ] **Step 3: PASS + commit** `feat: persist usage and redacted request logs`

---

### Task 3: CLI health + usage summary

**Files:**
- Modify: `src/cli.ts`, `src/http/app.ts`
- Test: `tests/cli.usage.test.ts`

**Interfaces:**
- `codex-proxy subscriptions health` — two rows: name, status, plan, breaker open/closed per target. Serve widens Phase 1 `GET /providers/auth` additively with `breakers: Record<TargetId, "open"|"closed">` from the injected `Breaker`. CLI tests pass `authSnapshot: () => app.request("/providers/auth").then(r => r.json())`. Production CLI GETs `http://127.0.0.1:${PORT}/providers/auth` (default PORT 10001). Do **not** `new Breaker()` in the CLI process and print that as serve state — that always shows closed while Phase 7 has Pro open.
- `codex-proxy usage summary` — per subscription **and actual_model**: requests, input, output, cache_read, cache_write, hit_ratio = cache_read/input (0 if input=0)
- Widen `main(argv, opts?: { store?: Store; stdout?: { write(s: string): void }; authSnapshot?: () => Promise<unknown> })` additively (Phase 1 `main(argv)` still works).

- [ ] **Step 1: Insert two usage rows and assert stdout**

```ts
it("usage summary prints both subscriptions and a hit ratio", async () => {
  const store = await openStore(mkdtempSync(join(tmpdir(), "cdx-cli-")));
  recordUsage(store, { requestId: "a", subscription: "pro", user: "u", device: "d", application: "claude-code", surface: "anthropic", requestedModel: "gpt", actualModel: "gpt-5.5", usage: { inputTokens: 10, outputTokens: 1, cacheReadTokens: 4, cacheWriteTokens: 0, reasoningTokens: 0 }, status: "ok" });
  recordUsage(store, { requestId: "b", subscription: "enterprise", user: "u", device: "d", application: "claude-code", surface: "anthropic", requestedModel: "gpt-ent", actualModel: "gpt-5.5", usage: { inputTokens: 20, outputTokens: 2, cacheReadTokens: 0, cacheWriteTokens: 0, reasoningTokens: 0 }, status: "ok" });
  const chunks: string[] = [];
  const { main } = await import("../src/cli.js");
  const code = await main(["usage", "summary"], { store, stdout: { write: (s: string) => chunks.push(s) } });
  expect(code).toBe(0);
  const out = chunks.join("");
  expect(out).toMatch(/pro/);
  expect(out).toMatch(/enterprise/);
  expect(out).toMatch(/0\.4|40%/);
});

it("subscriptions health prints both names and serve breaker open", async () => {
  const store = await openStore(mkdtempSync(join(tmpdir(), "cdx-cli-h-")));
  setStatus("pro", "ok", "pro");
  setStatus("enterprise", "ok", "enterprise");
  const breaker = new Breaker({ breaker_strike_threshold: 5 });
  breaker.strike("pro:gpt-5.5", "rate_limit");
  const cfgHttp = {
    subscriptions: [
      { name: "pro", concurrency_limit: 0, rpm_limit: 0 },
      { name: "enterprise", concurrency_limit: 0, rpm_limit: 0 },
    ],
    aliases: {
      gpt: { targets: [{ target: "pro:gpt-5.5", weight: 1 }, { target: "enterprise:gpt-5.5", weight: 0 }] },
      "gpt-pro": { targets: [{ target: "pro:gpt-5.5", weight: 1 }] },
      "gpt-ent": { targets: [{ target: "enterprise:gpt-5.5", weight: 1 }] },
    },
  } as AppConfig;
  const catalogLive = {
    pro: [{ id: "gpt-5.5", maxContextTokens: 272_000, maxInputTokens: 272_000, maxOutputTokens: 16_384 }],
    enterprise: [{ id: "gpt-5.5", maxContextTokens: 272_000, maxInputTokens: 272_000, maxOutputTokens: 16_384 }],
  };
  const app = createApp({ store, breaker, affinity: new Affinity(60_000), sigStore: new SigStore(60_000), hmacKey: Buffer.alloc(32, 3), cfg: cfgHttp, catalogLive });
  const chunks: string[] = [];
  const { main } = await import("../src/cli.js");
  const code = await main(["subscriptions", "health"], {
    store,
    stdout: { write: (s: string) => chunks.push(s) },
    authSnapshot: async () => (await app.request("/providers/auth")).json(),
  });
  expect(code).toBe(0);
  const out = chunks.join("");
  expect(out).toMatch(/pro/);
  expect(out).toMatch(/enterprise/);
  expect(out).toMatch(/pro:gpt-5\.5/);
  expect(out).toMatch(/open/i);
});
```

- [ ] **Step 2: Implement + commit** `feat: operator health and usage summary by subscription`

**Phase 6 done when:** logs/usage split accounts; abort unmetered; CLI shows both rows.

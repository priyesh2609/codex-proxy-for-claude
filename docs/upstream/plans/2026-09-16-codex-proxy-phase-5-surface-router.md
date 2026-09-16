# Codex Proxy Phase 5 — Anthropic Surface + Router

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Claude Code can POST `/anthropic/v1/messages` and `/s/{sub}/anthropic/v1/messages` against fixture transport: stream, tools, thinking, pin isolation, overflow standby, abort 499.

**Architecture:** Hono routes → keys → parse → `resolveRoute` → breaker/affinity → `anthropicToResponses` → `sendResponses` → Anthropic SSE. Dual-account tests land **in this phase**, not later.

**Tech Stack:** Phases 1–4.

**Spec:** §6.3, §6.7, §8, §9.

## Global Constraints

- `/s/{sub}` never retries onto the other account.
- Even-pick among closed positive-weight targets. `weight: 0` standby only when all positive-weight targets are open/ineligible/`needs-reauth`.
- SWRR is **out of scope** (Phase 7 deferred).
- OpenAI surface is **out of scope**.
- Client abort: 499, origin `client`, no breaker strike, not metered (meter comes in Phase 6 — still no strike now).

---

## File Structure

- Create: `src/router/resolve.ts`, `breaker.ts`, `affinity.ts`
- Create: `src/surface/anthropic/routes.ts`, `errors.ts`
- Modify: `src/http/app.ts`
- Test: `tests/router.pin.test.ts`, `tests/surface.messages.test.ts`, `tests/surface.models.test.ts`

---

### Task 1: Alias resolve + pin + overflow

**Files:**
- Create: `src/router/resolve.ts`, `breaker.ts`, `affinity.ts`
- Test: `tests/router.pin.test.ts`

**Interfaces:**
```ts
export function resolveRoute(opts: {
  alias: string; // after stripping [1m]
  surface: "anthropic";
  pathSub?: SubscriptionName;
  sessionId?: string;
  cfg: AppConfig;
  catalog: (name: SubscriptionName) => Set<string>;
  breaker: Breaker;
  affinity: Affinity;
  authStatus: (name: SubscriptionName) => AuthStatus;
  isEligible?: (name: SubscriptionName) => boolean; // Phase 6 RPM: false = ineligible, no breaker strike
}): { target: TargetId; subscription: SubscriptionName; model: string; dropContinuity: boolean } | { error: "not_found" | "exhausted_429" | "exhausted_503" }

export class Breaker {
  constructor(settings?: { breaker_strike_threshold?: number; circuit_open_ms?: number })
  strike(target: TargetId, kind: "rate_limit" | "server", retryAfterMs?: number): void
  isOpen(target: TargetId): boolean
  reset(): void // tests: close all circuits and zero strikeCount
  readonly strikeCount: number
}
export class Affinity {
  constructor(ttlMs: number)
  get(sessionId: string): TargetId | undefined
  set(sessionId: string, target: TargetId): void
  clear(sessionId: string): void
}
```

- [ ] **Step 1: Tests** — each `it` uses `new Breaker({ breaker_strike_threshold: 5 })` and `new Affinity(60_000)` (shared instance stays open and breaks later tests).

```ts
const cfg = {
  aliases: {
    gpt: { targets: [{ target: "pro:gpt-5.5", weight: 1 }, { target: "enterprise:gpt-5.5", weight: 0 }] },
    "gpt-pro": { targets: [{ target: "pro:gpt-5.5", weight: 1 }] },
    "gpt-ent": { targets: [{ target: "enterprise:gpt-5.5", weight: 1 }] },
  },
} as AppConfig;
function routeOpts(over: Record<string, unknown> = {}) {
  return {
    cfg,
    breaker: new Breaker({ breaker_strike_threshold: 5 }),
    affinity: new Affinity(60_000),
    catalog: () => new Set(["gpt-5.5"]),
    authStatus: () => "ok" as const,
    surface: "anthropic" as const,
    ...over,
  };
}
```

it("/s/enterprise on overflow alias gpt never returns pro", () => {
  const r = resolveRoute({ ...routeOpts(), alias: "gpt", pathSub: "enterprise" });
  expect("subscription" in r && r.subscription).toBe("enterprise");
});

it("pin with no remaining targets is not_found", () => {
  const r = resolveRoute({ ...routeOpts(), alias: "gpt-pro", pathSub: "enterprise" });
  expect("error" in r && r.error).toBe("not_found");
});

it("pin with isEligible false is exhausted_429 not not_found", () => {
  const r = resolveRoute({ ...routeOpts(), alias: "gpt-pro", pathSub: "pro", isEligible: () => false });
  expect("error" in r && r.error).toBe("exhausted_429");
});

it("weight 0 standby engages when pro circuit open", () => {
  const breaker = new Breaker({ breaker_strike_threshold: 5 });
  breaker.strike("pro:gpt-5.5", "rate_limit");
  const r = resolveRoute({ ...routeOpts({ breaker }), alias: "gpt" });
  expect("subscription" in r && r.subscription).toBe("enterprise");
  expect("dropContinuity" in r && r.dropContinuity).toBe(true);
});

it("needs-reauth on pro is ineligible like open circuit", () => {
  const r = resolveRoute({ ...routeOpts(), alias: "gpt", authStatus: (n) => (n === "pro" ? "needs-reauth" : "ok") });
  expect("subscription" in r && r.subscription).toBe("enterprise");
  expect("dropContinuity" in r && r.dropContinuity).toBe(true);
});

it("target missing from that subscription catalog is ineligible", () => {
  const r = resolveRoute({ ...routeOpts(), alias: "gpt-pro", catalog: (n) => (n === "pro" ? new Set() : new Set(["gpt-5.5"])) });
  expect("error" in r && r.error).toBe("not_found");
});

it("isEligible false on pro picks enterprise without striking breaker", () => {
  const breaker = new Breaker({ breaker_strike_threshold: 5 });
  const strikes = breaker.strikeCount;
  const r = resolveRoute({ ...routeOpts({ breaker }), alias: "gpt", isEligible: (n) => n !== "pro" });
  expect("subscription" in r && r.subscription).toBe("enterprise");
  expect("dropContinuity" in r && r.dropContinuity).toBe(true);
  expect(breaker.strikeCount).toBe(strikes);
});

it("same sessionId sticks to the first target", () => {
  const affinity = new Affinity(60_000);
  const a = resolveRoute({ ...routeOpts({ affinity }), alias: "gpt", sessionId: "s1" });
  const b = resolveRoute({ ...routeOpts({ affinity }), alias: "gpt", sessionId: "s1" });
  expect("target" in a && "target" in b && a.target).toBe(b.target);
});

it("open circuit invalidates affinity, picks standby, dropContinuity true", () => {
  const breaker = new Breaker({ breaker_strike_threshold: 5 });
  const affinity = new Affinity(60_000);
  const first = resolveRoute({ ...routeOpts({ breaker, affinity }), alias: "gpt", sessionId: "s1" });
  expect("subscription" in first && first.subscription).toBe("pro");
  breaker.strike("pro:gpt-5.5", "rate_limit");
  const next = resolveRoute({ ...routeOpts({ breaker, affinity }), alias: "gpt", sessionId: "s1" });
  expect("subscription" in next && next.subscription).toBe("enterprise");
  expect("dropContinuity" in next && next.dropContinuity).toBe(true);
  expect(affinity.get("s1")).toBe("enterprise:gpt-5.5");
});
```

- [ ] **Step 2: Implement even-pick (index++ % n). Affinity idle TTL from config (`parseDuration(settings.affinity_idle_ttl)`). Missing session id → pick without stickiness. Pin + `isEligible===false` with remaining catalog ids → `exhausted_429`; catalog-empty / no pin targets → `not_found`. `strike("rate_limit", retryAfterMs)` **opens immediately** for `retryAfterMs` (upstream `Retry-After` × 1000, else `x-codex-*-reset-at` delta, else **5000**, P0.7). `strike("server")` counts toward `breaker_strike_threshold` (example YAML 5) before opening. `isEligible === false` is ineligible like an open circuit but **does not** call `strike`. Overflow pick onto a different subscription because of `isEligible === false` or `needs-reauth` sets `dropContinuity: true` (same as open circuit) so Pro `encrypted_content` is never forwarded to Enterprise. Phase 6 tests: `new Breaker({ breaker_strike_threshold: 5 })`.

- [ ] **Step 3: PASS + commit** `feat: pin and overflow routing with per-target breakers`

---

### Task 2: Models list + [1m] + count_tokens routes

**Files:**
- Create: `src/surface/anthropic/routes.ts`
- Test: `tests/surface.models.test.ts`

**Interfaces:**
- `GET /anthropic/v1/models` and `GET /anthropic/v1/models/{id}` (and the same under `/s/{sub}/anthropic/…`). Unknown id → 404.
- Object shape spec §6.3. `capabilities.context_management` all false.
- Advertise `{alias}[1m]` iff every **filtered** target has `maxContextTokens >= 1_000_000`.
- Inference: capture `const oneM = model.endsWith("[1m]")` **before** strip; strip `[1m]` before `resolveRoute`.
- `POST .../count_tokens` uses Phase 4 tokenizer + same scale as `[1m]` request. If `fixtures/codex/tokenizer.json` is `unscaled_local` **and** this session has a last completed provider `input_tokens`, return that (same 1M ratio). First probe (no last-seen) = unscaled local, never 0.

- [ ] **Step 1: Tests** — this file owns `createApp` + `cfg` aliases + `catalogLive` + `headers`/`store` (do **not** import Task 1 `cfg` or Task 3 `app`). `/s/pro` hides `gpt-ent` if that alias has no Pro targets; `GET /anthropic/v1/models/gpt-pro` 200 with numeric `max_input_tokens` and `max_tokens`; unknown id 404; `count_tokens` returns `{ input_tokens: number }`; mixed `maxContextTokens` (one target < 1M) **must not** list `{alias}[1m]`.

```ts
const store = await openStore(mkdtempSync(join(tmpdir(), "cdx-s5m-")));
const issued = await issueKey(store, { user: "u", device: "d", application: "claude-code" });
const headers = { "x-api-key": issued.token, "content-type": "application/json", "anthropic-version": "2023-06-01" };
const cfg = {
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
const breaker = new Breaker({ breaker_strike_threshold: 5 });
const affinity = new Affinity(60_000);
const sigStore = new SigStore(60_000);
const hmacKey = Buffer.alloc(32, 3);
const app = createApp({ store, breaker, affinity, sigStore, hmacKey, cfg, catalogLive });
```

```ts
it("GET models/gpt-pro has numeric max_input_tokens and max_tokens", async () => {
  const res = await app.request("/anthropic/v1/models/gpt-pro", { headers });
  expect(res.status).toBe(200);
  const j = await res.json();
  expect(j.max_input_tokens).toBeGreaterThan(0);
  expect(j.max_tokens).toBeGreaterThan(0);
});

it("POST count_tokens returns input_tokens number", async () => {
  const res = await app.request("/anthropic/v1/messages/count_tokens", {
    method: "POST",
    headers,
    body: JSON.stringify({ model: "gpt", messages: [{ role: "user", content: "hi" }] }),
  });
  expect(res.status).toBe(200);
  const j = await res.json();
  expect(typeof j.input_tokens).toBe("number");
  expect(j.input_tokens).toBeGreaterThan(0);
});

it("/s/pro models list hides gpt-ent", async () => {
  const res = await app.request("/s/pro/anthropic/v1/models", { headers });
  const ids = (await res.json()).data.map((m: { id: string }) => m.id);
  expect(ids).toContain("gpt-pro");
  expect(ids).not.toContain("gpt-ent");
});

it("mixed maxContext does not advertise [1m]", async () => {
  const appMixed = createApp({
    store, breaker, affinity, sigStore, hmacKey, cfg,
    catalogLive: {
      pro: [{ id: "gpt-5.5", maxContextTokens: 1_000_000, maxInputTokens: 1_000_000 }],
      enterprise: [{ id: "gpt-5.5", maxContextTokens: 272_000, maxInputTokens: 272_000 }],
    },
  });
  const res = await appMixed.request("/anthropic/v1/models", { headers });
  const ids = (await res.json()).data.map((m: { id: string }) => m.id);
  expect(ids).toContain("gpt");
  expect(ids).not.toContain("gpt[1m]");
});
```

- [ ] **Step 2: Implement routes. `catalogLive` on `createApp` is the only catalog inject. Commit** `feat: anthropic models list and count_tokens`

---

### Task 3: Messages stream / non-stream / abort

**Files:**
- Modify: `src/surface/anthropic/routes.ts`, `errors.ts`
- Test: `tests/surface.messages.test.ts`

**Interfaces:**
- `POST /anthropic/v1/messages` and `/s/{sub}/anthropic/v1/messages`
- Stream: SSE events `message_start`, `content_block_start|delta|stop`, `message_delta`, `message_stop`
- Non-stream: buffer those into one `{ id, type:"message", role:"assistant", content, usage, stop_reason }`
- Widen `createApp` additively:
```ts
createApp(deps?: {
  store?: Store;
  fetchImpl?: typeof fetch;
  breaker?: Breaker;
  affinity?: Affinity;
  sigStore?: SigStore;
  hmacKey?: Buffer | null;
  cfg?: AppConfig;
  catalogLive?: Partial<Record<SubscriptionName, Array<{ id: string; maxInputTokens?: number; maxOutputTokens?: number; maxContextTokens?: number }>>>;
}): Hono
```
  Tests pass the **same** `breaker` instance they assert on. Seed `catalogLive` for **both** subs (`[{ id: "gpt-5.5", maxContextTokens: 272_000, maxInputTokens: 272_000, maxOutputTokens: 16_384 }]`) or every `/messages` is catalog `not_found`. `new SigStore(parseDuration(settings.affinity_idle_ttl))` once at serve (not per request). Pass `catalogLive` into `listModels(name, cfg, { live })`. Drop any `liveByTarget` global.
- **Wire PipelineContext** before translate:
```ts
const oneM = model.endsWith("[1m]");
const alias = model.replace(/\[1m]$/, "");
const ctx: PipelineContext = {
  subscription,
  keyId: apiKey.id,
  dropContinuity: route.dropContinuity,
  promptCacheKey: `${subscription}:${sessionId ?? "key:" + sha256hex(apiKey.id).slice(0, 12)}`,
};
```
  Call `mapUsage(u, { eligible: oneM, maxInputTokens })` on completed usage. Catch translate throws → Anthropic 400.
  Do not recompute the cache key inside translate if `ctx.promptCacheKey` is already set. Pass **unprefixed** `sessionId` into `sendResponses({ name, body, sessionId, signal: req.signal, fetchImpl })`. If Phase 0 froze unprefixed body keys, set `promptCacheKey` to that same unprefixed value.
  After `anthropicToResponses`, assign `responsesBody.model = route.model` in place (catalog id from `resolveRoute`, never the client alias or `[1m]`) and keep `responsesBody.stream === true`. Do not rebuild the object (that would move `model` to the last key).
- Pin path auth-dead: 401 `authentication_error`
- Context overflow phrase: 400 `invalid_request_error` verbatim
- Images forwarded; capability 400 → 400, no text-only retry
- Abort: `req.signal` → cancel transport, **499** if writable

- [ ] **Step 1: Tests with fixture transport**

```ts
const store = await openStore(mkdtempSync(join(tmpdir(), "cdx-s5-")));
const issued = await issueKey(store, { user: "u", device: "d", application: "claude-code" });
const k = issued.token;
const headers = { "x-api-key": k, "content-type": "application/json", "anthropic-version": "2023-06-01" };
const hiBody = JSON.stringify({ model: "gpt", messages: [{ role: "user", content: "hi" }] });
const toolBody = JSON.stringify({ model: "gpt", tools: [{ name: "x", input_schema: { type: "object" } }], messages: [{ role: "user", content: "hi" }] });
const streamBody = hiBody;
const imageBody = JSON.stringify({ model: "gpt", messages: [{ role: "user", content: [{ type: "image", source: { type: "base64", media_type: "image/png", data: "abc" } }] }] });
const breaker = new Breaker({ breaker_strike_threshold: 5 });
const affinity = new Affinity(60_000);
const sigStore = new SigStore(60_000);
const hmacKey = Buffer.alloc(32, 3);
const cfg = {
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
function fixtureSse(name: SubscriptionName): Response {
  const sse = JSON.parse(readFileSync(`fixtures/codex/${name}/responses-turn1.http.json`, "utf8")).sse as SseFrame[];
  const body = sse.map((f) => `${f.event ? `event: ${f.event}\n` : ""}data: ${f.data}\n\n`).join("");
  return new Response(body, { headers: { "content-type": "text/event-stream" } });
}
setStatus("pro", "ok");
setStatus("enterprise", "ok");
let fetchImpl: typeof fetch = async () => fixtureSse("pro");
afterEach(() => {
  fetchImpl = async () => fixtureSse("pro");
  setStatus("pro", "ok");
  setStatus("enterprise", "ok");
  breaker.reset();
});
const app = createApp({ store, fetchImpl: (...args) => fetchImpl(...args), breaker, affinity, sigStore, hmacKey, cfg, catalogLive });
```

```ts
it("streams tool_use with input_json_delta and stop_reason tool_use", async () => {
  fetchImpl = async () => {
    const sse = [
      { event: null, data: JSON.stringify({ type: "response.output_item.added", item: { type: "function_call", call_id: "c1", name: "x", arguments: "" } }) },
      { event: null, data: JSON.stringify({ type: "response.function_call_arguments.delta", delta: "{\"a\":1}" }) },
      { event: null, data: JSON.stringify({ type: "response.completed", response: { status: "completed" } }) },
    ];
    const body = sse.map((f) => `${f.event ? `event: ${f.event}\n` : ""}data: ${f.data}\n\n`).join("");
    return new Response(body, { headers: { "content-type": "text/event-stream" } });
  };
  const res = await app.request("/anthropic/v1/messages", {
    method: "POST",
    headers,
    body: JSON.stringify({ model: "gpt", stream: true, tools: [{ name: "x", input_schema: { type: "object" } }], messages: [{ role: "user", content: "hi" }] }),
  });
  const text = await res.text();
  expect(text).toMatch(/input_json_delta/);
  expect(text).toMatch(/"stop_reason":"tool_use"/);
});
it("499 on abort does not strike breaker", async () => {
  const strikes = breaker.strikeCount;
  const ac = new AbortController();
  const p = app.request("/anthropic/v1/messages", { method: "POST", headers: { "x-api-key": k, "content-type": "application/json" }, body: streamBody, signal: ac.signal });
  ac.abort();
  const res = await p;
  expect(res.status).toBe(499);
  expect((await res.json()).error.type).toBe("client_canceled");
  expect(breaker.strikeCount).toBe(strikes);
});
it("enterprise pin never sends Pro bearer", async () => {
  const auths: string[] = [];
  seedToken("enterprise", "tok_ent");
  seedToken("pro", "tok_pro");
  fetchImpl = async (_i, init) => {
    auths.push(new Headers(init?.headers).get("authorization") ?? "");
    return fixtureSse("enterprise");
  };
  await app.request("/s/enterprise/anthropic/v1/messages", { method: "POST", headers, body: hiBody });
  expect(auths.join()).toContain("tok_ent");
  expect(auths.join()).not.toContain("tok_pro");
});
it("upstream JSON model is gpt-5.5 not alias gpt", async () => {
  const posted: unknown[] = [];
  fetchImpl = async (_i, init) => {
    posted.push(JSON.parse(String(init?.body ?? "{}")));
    return fixtureSse("pro");
  };
  await app.request("/anthropic/v1/messages", { method: "POST", headers, body: hiBody });
  expect((posted[0] as { model: string; stream: boolean }).model).toBe("gpt-5.5");
  expect((posted[0] as { stream: boolean }).stream).toBe(true);
});
it("pin path needs-reauth is 401 authentication_error and does not call the sibling", async () => {
  setStatus("enterprise", "needs-reauth");
  const res = await app.request("/s/enterprise/anthropic/v1/messages", { method: "POST", headers, body: hiBody });
  expect(res.status).toBe(401);
  expect((await res.json()).error.type).toBe("authentication_error");
  setStatus("enterprise", "ok");
});
it("overflow 429 retries enterprise on the same request with new cache key and dropContinuity", async () => {
  const hmac = mintHmac("pro", "enc-blob", hmacKey);
  sigStore.put(hmac, { subscription: "pro", encrypted: "enc-blob" });
  let n = 0;
  const keys: string[] = [];
  const bodies: string[] = [];
  fetchImpl = async (_i, init) => {
    n++;
    const body = String(init?.body ?? "{}");
    bodies.push(body);
    keys.push(JSON.parse(body).prompt_cache_key);
    if (n === 1) return new Response("{}", { status: 429, headers: { "retry-after": "2" } });
    return fixtureSse("enterprise");
  };
  const thinkingBody = JSON.stringify({
    model: "gpt",
    messages: [
      { role: "user", content: "hi" },
      { role: "assistant", content: [{ type: "thinking", thinking: "sum", signature: hmac }] },
      { role: "user", content: "again" },
    ],
  });
  const res = await app.request("/anthropic/v1/messages", { method: "POST", headers: { ...headers, "x-claude-code-session-id": "s1" }, body: thinkingBody });
  expect(res.status).toBe(200);
  expect(n).toBe(2);
  const go = readFileSync("docs/PHASE0-GO-NO-GO.md", "utf8");
  const unprefixed = /P0\.3 prefixed vs unprefixed key hits/i.test(go) && /unprefixed/i.test(go.split("P0.3 prefixed vs unprefixed")[1]?.split("\n")[0] ?? "");
  if (unprefixed) {
    expect(keys[0]).toBe("s1");
    expect(keys[1]).toBe("s1");
  } else {
    expect(keys[0].startsWith("pro:")).toBe(true);
    expect(keys[1].startsWith("enterprise:")).toBe(true);
  }
  expect(bodies[0]).toContain("enc-blob");
  expect(bodies[1]).not.toContain("enc-blob");
  expect(bodies[1]).not.toContain("encrypted_content");
  expect(breaker.isOpen("pro:gpt-5.5")).toBe(true);
});
it("usage-limit SSE on HTTP 200 overflows like 429 when P0.7 froze that frame", async () => {
  const go = readFileSync("docs/PHASE0-GO-NO-GO.md", "utf8");
  if (!/usage-limit SSE/i.test(go)) return;
  let n = 0;
  fetchImpl = async () => {
    n++;
    if (n === 1) return new Response("data: {\"type\":\"error\",\"error\":{\"message\":\"usage limit\"}}\n\n", { status: 200, headers: { "content-type": "text/event-stream" } });
    return fixtureSse("enterprise");
  };
  const res = await app.request("/anthropic/v1/messages", { method: "POST", headers, body: hiBody });
  expect(res.status).toBe(200);
  expect(n).toBe(2);
});
it("non-stream buffers one message with stop_reason and usage", async () => {
  const res = await app.request("/anthropic/v1/messages", { method: "POST", headers, body: JSON.stringify({ model: "gpt", stream: false, messages: [{ role: "user", content: "hi" }] }) });
  expect(res.status).toBe(200);
  const j = await res.json();
  expect(j.type).toBe("message");
  expect(j.stop_reason).toMatch(/end_turn|tool_use|max_tokens/);
  expect(j.usage).toBeTruthy();
});
it("[1m] request scales input_tokens on the Anthropic payload", async () => {
  const app1m = createApp({
    store, fetchImpl: async () => new Response("data: {\"type\":\"response.completed\",\"response\":{\"usage\":{\"input_tokens\":272000,\"output_tokens\":1}}}\n\n", { headers: { "content-type": "text/event-stream" } }),
    breaker, affinity, sigStore, hmacKey, cfg, catalogLive,
  });
  const res = await app1m.request("/anthropic/v1/messages", { method: "POST", headers, body: JSON.stringify({ model: "gpt[1m]", stream: false, messages: [{ role: "user", content: "hi" }] }) });
  const j = await res.json();
  expect(j.usage.input_tokens).toBe(Math.ceil(272_000 * 1_000_000 / 272_000));
});
it("image capability 400 is returned once with no text-only retry", async () => {
  let n = 0;
  fetchImpl = async () => {
    n++;
    return new Response(JSON.stringify({ error: { message: "image input is not supported" } }), { status: 400 });
  };
  const res = await app.request("/anthropic/v1/messages", { method: "POST", headers, body: imageBody });
  expect(res.status).toBe(400);
  expect(n).toBe(1);
  expect((await res.json()).error.type).toBe("invalid_request_error");
});
it("context overflow phrase is 400 invalid_request_error verbatim", async () => {
  fetchImpl = async () => new Response(JSON.stringify({ error: { message: "exceeds the context window" } }), { status: 400 });
  const res = await app.request("/anthropic/v1/messages", { method: "POST", headers, body: hiBody });
  expect(res.status).toBe(400);
  const j = await res.json();
  expect(j.error.type).toBe("invalid_request_error");
  expect(j.error.message).toContain("exceeds the context window");
});
```

- [ ] **Step 2: Implement error table from spec §9. Hot path calls `sendResponses({ name, body, sessionId, signal: req.signal, fetchImpl })` (Phase 3) — not raw `postResponses`. Catch `{ status, headers }` from `sendResponses`: 429/5xx strike + overflow retry; 401 maps per §9. On overflow alias, **do not** return yet — `resolveRoute` again with the struck target open, `dropContinuity=true`, rebuild `PipelineContext.promptCacheKey` with the **new** `subscription`, POST once more. **Do not** import or call `acquire`/`release` in this phase (Phase 6 wraps the loop). `/s/{sub}` never issues a second POST to the other account. Non-429 4xx: no strike, no retry. If P0.7 froze usage-limit SSE, treat HTTP 200 + that frame as 429 for overflow.

Construct **one** `SigStore` at `serve` (`ttlMs = parseDuration(settings.affinity_idle_ttl)`) and **one** `hmacKey = loadHmacKey(dataDir)`. Pass those into every `anthropicToResponses` / `responsesSseToAnthropicEvents`. Do **not** `new SigStore()` per request.

Widen `startServe` additively: after `openStore`, call `createApp({ store, fetchImpl, cfg, breaker, affinity, sigStore, hmacKey })`. `catalogLive` is tests-only; serve uses `listModels` live catalogs. Leaving Phase 3's `{ store, fetchImpl, cfg }` means Phase 7 `serve` has no breaker/HMAC and every `/messages` is catalog `not_found`.

- [ ] **Step 3: PASS + commit** `feat: anthropic messages surface with pin isolation`

**Phase 5 done when:** fixture-backed Claude Code wire works for pin + overflow + abort. No live ChatGPT required. Owner live gate is Phase 7.

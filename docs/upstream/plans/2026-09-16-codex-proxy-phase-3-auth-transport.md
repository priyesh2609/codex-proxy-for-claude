# Codex Proxy Phase 3 — Auth, Catalog, Transport

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Two isolated ChatGPT logins and a fixture-backed Responses client whose headers cannot leak across `pro` / `enterprise`.

**Architecture:** Each subscription has `$DATA_DIR/subscriptions/<name>` as `CODEX_HOME`. `auth.ts` is the **only** file that imports `@openai/codex-sdk`. `transport.ts` uses `httpClient.ts` (one client per subscription) and, in tests, replays Phase 0 fixtures.

**Tech Stack:** Phase 1 + `@openai/codex-sdk`. Fake SDK in tests.

**Spec:** §6.8, §10, §18, Phase 0 `docs/PHASE0-GO-NO-GO.md` (must be `GO=yes`).

## Global Constraints

- `login` without `--subscription` exits 2.
- Second login prefers device-code (spec §10).
- Import-once: SHA-256 of `auth.json` bytes cannot be used by the sibling.
- 401: one refresh then `needs-reauth`. No breaker in this phase.
- Never `startThread` / `run` / `runStreamed`.

---

## File Structure

- Create: `src/provider/codex/auth.ts`, `session.ts`, `catalog.ts`, `transport.ts`, `httpClient.ts`
- Modify: `src/provider/codex/health.ts`, `src/cli.ts`
- Test: `tests/auth.homes.test.ts`, `tests/transport.headers.test.ts`, `tests/catalog.test.ts`
- Fixture loader: `src/provider/codex/fixtures.ts`

---

### Task 1: Isolated homes + login CLI

**Files:**
- Create: `src/provider/codex/auth.ts`
- Test: `tests/auth.homes.test.ts`

**Interfaces:**
```ts
export function homeFor(dataDir: string, name: SubscriptionName): string
export async function login(opts: {
  dataDir: string;
  name: SubscriptionName;
  importDefault?: boolean;
  defaultCodexHome?: string; // tests; production default ~/.codex
  yamlPlan?: string; // YAML subscriptions[].plan; mismatch WARNs unless --strict-plan (deferred)
  warn?: (msg: string) => void;
  sdk?: CodexAuth;
}): Promise<{ plan?: string; accountId?: string }>
export async function logout(dataDir: string, name: SubscriptionName): Promise<void>
export async function reauth(opts: Parameters<typeof login>[0]): Promise<{ plan?: string; accountId?: string }>
// reauth === login for that name only; does not unlink first; sibling untouched
export interface CodexAuth {
  login(home: string): Promise<{ plan?: string; accountId?: string }>;
  account(home: string): Promise<{ plan?: string; accountId?: string }>;
}
```

- [ ] **Step 1: Failing tests**

```ts
it("login without subscription is not callable from CLI", async () => {
  const { main } = await import("../src/cli.js");
  await expect(main(["login"])).resolves.toBe(2);
});
it("reauth without --subscription exits 2", async () => {
  const { main } = await import("../src/cli.js");
  await expect(main(["reauth"])).resolves.toBe(2);
});

it("two homes do not share auth.json", async () => {
  const dir = mkdtempSync(join(tmpdir(), "cdx-a-"));
  const fake: CodexAuth = {
    async login(home) {
      await mkdir(home, { recursive: true });
      await writeFile(join(home, "auth.json"), JSON.stringify({ access: home }), { mode: 0o600 });
      return { plan: home.includes("enterprise") ? "enterprise" : "pro", accountId: home };
    },
    async account() { return {}; },
  };
  await login({ dataDir: dir, name: "pro", sdk: fake });
  await login({ dataDir: dir, name: "enterprise", sdk: fake });
  const pro = readFileSync(join(dir, "subscriptions/pro/auth.json"), "utf8");
  const ent = readFileSync(join(dir, "subscriptions/enterprise/auth.json"), "utf8");
  expect(pro).not.toEqual(ent);
  expect(statSync(join(dir, "subscriptions/pro/auth.json")).mode & 0o777).toBe(0o600);
});

it("YAML plan mismatch WARNs and still sets status ok", async () => {
  const warnings: string[] = [];
  const dir = mkdtempSync(join(tmpdir(), "cdx-plan-"));
  const fake: CodexAuth = {
    async login(home) {
      await mkdir(home, { recursive: true });
      await writeFile(join(home, "auth.json"), "{}", { mode: 0o600 });
      return { plan: "plus", accountId: "a" };
    },
    async account() { return { plan: "plus", accountId: "a" }; },
  };
  await login({ dataDir: dir, name: "pro", sdk: fake, yamlPlan: "pro", warn: (m) => warnings.push(m) });
  expect(getStatus("pro")).toBe("ok");
  expect(warnings.join()).toMatch(/plan/i);
});

it("refuses to import the same auth.json bytes into the second subscription", async () => {
  const dir = mkdtempSync(join(tmpdir(), "cdx-imp-"));
  const src = join(dir, "default-codex", "auth.json");
  await mkdir(join(dir, "default-codex"), { recursive: true });
  await writeFile(src, JSON.stringify({ access: "same" }), { mode: 0o600 });
  const fake: CodexAuth = {
    async login() { throw new Error("should import, not login"); },
    async account() { return { plan: "pro", accountId: "a" }; },
  };
  await login({ dataDir: dir, name: "pro", importDefault: true, defaultCodexHome: join(dir, "default-codex"), sdk: fake });
  expect(statSync(join(dir, "subscriptions/pro/auth.json")).mode & 0o777).toBe(0o600);
  await expect(
    login({ dataDir: dir, name: "enterprise", importDefault: true, defaultCodexHome: join(dir, "default-codex"), sdk: fake }),
  ).rejects.toThrow(/already imported/i);
});

it("logout without --subscription exits 2", async () => {
  const { main } = await import("../src/cli.js");
  await expect(main(["logout"])).resolves.toBe(2);
});

it("logout pro leaves enterprise auth.json and status", async () => {
  const dir = mkdtempSync(join(tmpdir(), "cdx-lo-"));
  const fake: CodexAuth = {
    async login(home) {
      await mkdir(home, { recursive: true });
      await writeFile(join(home, "auth.json"), JSON.stringify({ access: home }), { mode: 0o600 });
      return { plan: home.includes("enterprise") ? "enterprise" : "pro", accountId: home };
    },
    async account() { return {}; },
  };
  await login({ dataDir: dir, name: "pro", sdk: fake });
  await login({ dataDir: dir, name: "enterprise", sdk: fake });
  await logout(dir, "pro");
  expect(existsSync(join(dir, "subscriptions/enterprise/auth.json"))).toBe(true);
  expect(getStatus("enterprise")).not.toBe("pending");
});
```

- [ ] **Step 2: Implement `homeFor` = `join(dataDir, "subscriptions", name)`. Print that path before login. CLI: `login --subscription <name> [--import-default-codex-home]`. **Spawn** `codex login` / one-shot SDK as a **child** with `env.CODEX_HOME = home` — do not assign `process.env.CODEX_HOME` on the serve process. Force file credentials (not Auto/keyring). On success: `subscription_state.onboarded=1`, **`setStatus(name, "ok", plan)`**. Import copies `defaultCodexHome ?? ~/.codex` `auth.json` to dest **0600**; refuse if source file missing (keyring-only) or SHA already imported or JWT `chatgpt_account_id` matches the sibling.

- [ ] **Step 3: `logout` unlinks that `auth.json` only; sets `subscription_state.onboarded=0` and `setStatus(name, "pending")`. `reauth --subscription <name>` is the same as `login` for that name (does not delete first). Missing `--subscription` on `reauth` exits 2.

- [ ] **Step 4: PASS + commit** `feat: isolate ChatGPT logins per subscription home`

---

### Task 2: Per-subscription HTTP client + fixture transport

**Files:**
- Create: `src/provider/codex/httpClient.ts`, `transport.ts`, `fixtures.ts`
- Test: `tests/transport.headers.test.ts`

**Interfaces:**
```ts
export function clientFor(name: SubscriptionName): HttpClient
export type SseFrame = { event: string | null; data: string }
export function loadFixture(sub: SubscriptionName, name: string): { request: unknown; sse: SseFrame[] }
export async function postResponses(opts: {
  subscription: SubscriptionName;
  accessToken: string;
  accountHeaders: Record<string, string>;
  sessionId?: string;
  body: unknown;
  signal?: AbortSignal;
  fetchImpl?: typeof fetch;
}): AsyncIterable<SseFrame>
```

Frozen URL/headers come from Phase 0 GO-NO-GO. Tests inject a mock fetch.

- [ ] **Step 1: Header-leak test**

```ts
it("never sends Pro authorization on an Enterprise POST", async () => {
  const seen: Array<{ sub: string; auth: string | undefined; account: string | undefined; session: string | undefined; thread: string | undefined; names: string[] }> = [];
  const fetchMock: typeof fetch = async (input, init) => {
    const h = new Headers(init?.headers);
    seen.push({
      sub: String(input),
      auth: h.get("authorization") ?? undefined,
      account: h.get("chatgpt-account-id") ?? undefined,
      session: h.get("session-id") ?? undefined,
      thread: h.get("thread-id") ?? undefined,
      names: [...h.keys()].map((k) => k.toLowerCase()),
    });
    return new Response("data: {\"type\":\"response.completed\"}\n\n", {
      headers: { "content-type": "text/event-stream" },
    });
  };
  await collect(postResponses({
    subscription: "pro", accessToken: "tok_pro",
    accountHeaders: { "chatgpt-account-id": "acc_pro" }, sessionId: "s-pro", body: {}, fetchImpl: fetchMock,
  }));
  await collect(postResponses({
    subscription: "enterprise", accessToken: "tok_ent",
    accountHeaders: { "chatgpt-account-id": "acc_ent" }, sessionId: "s-ent", body: {}, fetchImpl: fetchMock,
  }));
  expect(seen[0].auth).toBe("Bearer tok_pro");
  expect(seen[1].auth).toBe("Bearer tok_ent");
  expect(seen[1].account).toBe("acc_ent");
  expect(seen[1].auth).not.toContain("tok_pro");
  expect(seen[0].session).toBe("s-pro");
  expect(seen[1].session).toBe("s-ent");
  expect(seen[1].session).not.toBe("s-pro");
  expect(seen[0].thread).toBe("s-pro");
  expect(seen[1].thread).toBe("s-ent");
  expect(seen[0].thread).toBe(seen[0].session);
  expect(seen[0].names).toEqual(expect.arrayContaining(["authorization", "chatgpt-account-id", "session-id", "thread-id"]));
  const fixtureHeaders = Object.keys(JSON.parse(readFileSync("fixtures/codex/pro/responses-turn1.http.json", "utf8")).request.headers).map((k: string) => k.toLowerCase());
  for (const name of fixtureHeaders) {
    expect(seen[0].names).toContain(name);
  }
});
```

- [ ] **Step 2: Fixture replay test**

```ts
it("loadFixture parses SSE and drops unknown event types", () => {
  const { sse } = loadFixture("pro", "responses-turn1");
  expect(sse.length).toBeGreaterThan(0);
  expect(sse.every((f) => f.event !== "nope")).toBe(true);
  const mixed: SseFrame[] = [...sse, { event: "nope", data: "{}" }];
  const parsed = mixed.filter((f) => f.event !== "nope");
  expect(parsed).toEqual(sse);
});
```

- [ ] **Step 3: Implement two clients** (Map keyed by subscription). Default headers **not** on `globalThis.fetch`. Copy **every** P0.1 frozen header name from the fixture `request.headers` (and GO-NO-GO). Always set `session-id` and `thread-id` to the **unprefixed** `sessionId`. Cookie jars stay per client.

- [ ] **Step 4: PASS + commit** `feat: per-subscription Codex Responses transport`

---

### Task 3: Session refresh + catalog + health probe

**Files:**
- Create: `src/provider/codex/session.ts`, `catalog.ts`
- Modify: `health.ts`, `src/cli.ts` (or `app.ts`) — **serve** must call the boot probe + keep-alive
- Test: `tests/catalog.test.ts`

**Interfaces:**
```ts
export function getAccessToken(name: SubscriptionName, opts?: { refresh?: () => Promise<string> }): Promise<string>
export function seedToken(name: SubscriptionName, token: string): void
export function seedRefresh(name: SubscriptionName, refresh: () => Promise<string>): void
export function seedAccount(name: SubscriptionName, chatgptAccountId: string): void
export function listModels(name: SubscriptionName, cfg: AppConfig, opts?: { live?: Array<{ id: string; maxInputTokens?: number; maxOutputTokens?: number; maxContextTokens?: number }> }): Promise<Array<{ id: string; maxInputTokens?: number; maxOutputTokens?: number; maxContextTokens?: number }>>
export function modelsFor(home: string): Promise<Array<{ id: string; maxInputTokens?: number; maxOutputTokens?: number; maxContextTokens?: number }>>
export async function sendResponses(opts: {
  name: SubscriptionName;
  body: unknown;
  sessionId?: string;
  signal?: AbortSignal;
  fetchImpl?: typeof fetch;
}): AsyncIterable<SseFrame>
export async function tickKeepAlive(opts: {
  fetchImpl: typeof fetch;
  tokens: Partial<Record<SubscriptionName, string>>;
  accounts?: Partial<Record<SubscriptionName, string>>;
}): Promise<void>
export async function probeOnboardedHomes(opts: { dataDir: string; fetchImpl?: typeof fetch }): Promise<void>
export async function startServe(opts: { dataDir: string; cfg: AppConfig; fetchImpl?: typeof fetch }): Promise<Hono>
```

- [ ] **Step 1: Tests**

```ts
it("Pro refresh lock does not block Enterprise getAccessToken", async () => {
  let proStarted = false;
  let entDone = false;
  const slowPro = new Promise<string>((resolve) => {
    proStarted = true;
    setTimeout(() => resolve("tok_pro"), 80);
  });
  const fastEnt = Promise.resolve("tok_ent").then((t) => {
    expect(proStarted).toBe(true);
    entDone = true;
    return t;
  });
  const [a, b] = await Promise.all([
    getAccessToken("pro", { refresh: () => slowPro }),
    getAccessToken("enterprise", { refresh: () => fastEnt }),
  ]);
  expect(entDone).toBe(true);
  expect(a).toBe("tok_pro");
  expect(b).toBe("tok_ent");
});
it("401 retries once then sets needs-reauth without touching sibling", async () => {
  setStatus("pro", "ok");
  setStatus("enterprise", "ok");
  seedToken("enterprise", "tok_ent");
  seedRefresh("enterprise", async () => "tok_ent_2");
  let entHits = 0;
  let proHits = 0;
  const fetchImpl: typeof fetch = async (_input, init) => {
    const auth = new Headers(init?.headers).get("authorization") ?? "";
    if (auth.includes("tok_ent")) {
      entHits++;
      return new Response("{}", { status: 401 });
    }
    proHits++;
    return new Response("{}", { status: 200 });
  };
  await expect(collect(sendResponses({ name: "enterprise", body: {}, fetchImpl }))).rejects.toMatchObject({ status: 401 });
  expect(entHits).toBe(2); // original + one refresh retry
  expect(getStatus("enterprise")).toBe("needs-reauth");
  expect(getStatus("pro")).toBe("ok");
  expect(proHits).toBe(0);
});
it("does not copy Pro catalog into Enterprise", async () => {
  const cfg = { subscriptions: [
    { name: "pro", models: "auto" },
    { name: "enterprise", models: "auto" },
  ] } as AppConfig;
  expect(await listModels("pro", cfg, { live: [{ id: "gpt-5.5" }, { id: "gpt-5.4" }] })).not.toEqual(
    await listModels("enterprise", cfg, { live: [{ id: "gpt-5.5" }] }),
  );
});
it("YAML models list intersects live catalog; empty list is no targets", async () => {
  const cfgAllow = { subscriptions: [{ name: "enterprise", models: ["work-only"] }] } as AppConfig;
  expect(await listModels("enterprise", cfgAllow, { live: [{ id: "gpt-5.5" }] })).toEqual([]);
  const cfgAuto = { subscriptions: [{ name: "pro", models: "auto" }] } as AppConfig;
  expect((await listModels("pro", cfgAuto, { live: [{ id: "gpt-5.5" }, { id: "gpt-5.4" }] })).map((m) => m.id)).toEqual(["gpt-5.5", "gpt-5.4"]);
});
it("keep-alive isolates tokens (P0.12-aware)", async () => {
  seedAccount("pro", "acc_pro");
  seedAccount("enterprise", "acc_ent");
  const go = readFileSync("docs/PHASE0-GO-NO-GO.md", "utf8");
  const catalogCaptured = /P0\.12 catalog GET URL[^\n]*captured/i.test(go) && !/P0\.12 catalog GET URL[^\n]*not captured/i.test(go);
  const seen: Array<{ auth: string | null; account: string | null }> = [];
  const fetchImpl: typeof fetch = async (_input, init) => {
    const h = new Headers(init?.headers);
    seen.push({ auth: h.get("authorization"), account: h.get("chatgpt-account-id") });
    return new Response("{}", { status: 200 });
  };
  await tickKeepAlive({
    fetchImpl,
    tokens: { pro: "tok_pro", enterprise: "tok_ent" },
    accounts: { pro: "acc_pro", enterprise: "acc_ent" },
  });
  const ent = seen.find((s) => s.auth === "Bearer tok_ent");
  const pro = seen.find((s) => s.auth === "Bearer tok_pro");
  expect(ent).toBeTruthy();
  expect(pro).toBeTruthy();
  expect(ent?.auth).not.toContain("tok_pro");
  if (catalogCaptured) {
    expect(ent?.account).toBe("acc_ent");
    expect(pro?.account).toBe("acc_pro");
    expect(ent?.account).not.toBe(pro?.account);
  }
});
it("keep-alive ticks enterprise when pro token is absent", async () => {
  seedAccount("enterprise", "acc_ent");
  const seen: string[] = [];
  const fetchImpl: typeof fetch = async (_input, init) => {
    seen.push(new Headers(init?.headers).get("authorization") ?? "");
    return new Response("{}", { status: 200 });
  };
  await tickKeepAlive({
    fetchImpl,
    tokens: { enterprise: "tok_ent" },
    accounts: { enterprise: "acc_ent" },
  });
  expect(seen.some((a) => a.includes("tok_ent"))).toBe(true);
  expect(seen.some((a) => a.includes("tok_pro"))).toBe(false);
});
```

- [ ] **Step 2: Implement single-flight `Map<SubscriptionName, Promise<string>>`. Catalog stored per name in memory (+ sqlite optional). `sendResponses` loads **that** home's bearer + frozen P0 account headers (`chatgpt-account-id` and other load-bearing names for `name` only), passes `signal`/`sessionId` through to `postResponses`. On HTTP 401: refresh once and retry; second 401 → `setStatus(name, "needs-reauth")` and throw `{ status: 401 }` without touching the sibling. On HTTP 429/5xx: throw `{ status, headers }` (no refresh) so Phase 5 overflow can catch it. Persist `chatgpt-account-id` on login (spec §10). If P0.12 is `not captured`, keep-alive is **token refresh only** (no invented models URL); still two clients; classify by `Authorization`. Do **not** invent a models HTTP path. **Catalog fill (required):** `listModels` without `opts.live` must not return empty after serve-start. Export `modelsFor(home)` from `auth.ts` (SDK `models()` or shipped `models.json` filtered by plan — SDK import stays in `auth.ts` only) and union with the P0.8 frozen id list + static max-token table into the per-name in-memory catalog. Phase 5 serve has no `catalogLive`; an empty catalog makes every `/messages` catalog `not_found`. If P0.12 is captured, GET that URL per name with that bearer **and** seeded `chatgpt-account-id`, then merge into that same per-name catalog.

`startServe` (called from `main(["serve"])` after migrate):
- `const store = await openStore(dataDir)` then `createApp({ store, fetchImpl, cfg })` (Phase 5 only **adds** `breaker` / `affinity` / `sigStore` / `hmacKey` / `catalogLive` on that object).
- `await probeOnboardedHomes({ dataDir, fetchImpl })` — reads that home's `auth.json` and `seedToken` / `seedAccount`. Always runs, even when keepalive is `0`/`0s`.
- `keepMs = parseDuration(cfg.settings.keepalive_interval)` (not `Number("10m")`). If `keepMs > 0`, `setInterval` a per-tick async function that, **for each onboarded name independently**, `try`s `getAccessToken(name)` and passes only successful names into `tickKeepAlive` (`Partial<Record<…>>`). A throw / missing `auth.json` / `needs-reauth` on `pro` must still probe `enterprise` (WARN with the failing subscription name; do not mark the sibling `unknown`). Do not `await getAccessToken("pro")` and `await getAccessToken("enterprise")` as one all-or-nothing pair. Do not `setInterval(tickKeepAlive)` as a bare function reference.
Do not require tests to call `probeOnboardedHomes` themselves.

- [ ] **Step 2b: Serve-start probe (hermetic)**

```ts
it("serve-start probe with fake auth.json makes /ready 200 without live ChatGPT", async () => {
  const dir = mkdtempSync(join(tmpdir(), "cdx-ready-"));
  await mkdir(join(dir, "subscriptions/pro"), { recursive: true });
  await writeFile(join(dir, "subscriptions/pro/auth.json"), JSON.stringify({ tokens: { access_token: "tok_pro", account_id: "acc_pro" } }), { mode: 0o600 });
  const cfg = { subscriptions: [{ name: "pro", models: "auto" }, { name: "enterprise", models: "auto" }], settings: { keepalive_interval: "0s" } } as AppConfig;
  const fetchImpl: typeof fetch = async () => new Response("{}", { status: 200 });
  const app = await startServe({ dataDir: dir, cfg, fetchImpl });
  expect((await app.request("/ready")).status).toBe(200);
  expect(await getAccessToken("pro")).toBe("tok_pro");
  expect((await listModels("pro", cfg)).length).toBeGreaterThan(0);
  expect(getStatus("enterprise")).toBe("pending");
});
it("missing auth.json stays pending and /ready is 503", async () => {
  const app = createApp({ fetchImpl: async () => new Response("{}", { status: 200 }) });
  expect(getStatus("pro")).toBe("pending");
  expect((await app.request("/ready")).status).toBe(503);
});
```

- [ ] **Step 3: Static max-token table** for ids the SDK omits — seed from Phase 0 notes; missing max skips `[1m]` later. `listModels(name, cfg, opts?)` returns (`opts.live` or in-memory catalog) ∩ `subscriptions[].models` (`auto` = live set; `[]` = empty). Tests **must** pass `opts.live` (do not rely on a process-global catalog map).

- [ ] **Step 4: PASS + commit** `feat: per-account token cache catalog and auth health`

**Phase 3 done when:** two homes, header-leak test green, fixture SSE parse green, sibling auth failure isolated. Live Claude Code is **not** required (Phase 7).

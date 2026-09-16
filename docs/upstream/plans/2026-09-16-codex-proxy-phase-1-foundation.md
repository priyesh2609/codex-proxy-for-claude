# Codex Proxy Phase 1 — Foundation

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** A new TypeScript repo that boots `codex-proxy serve`, loads the complete dual-account `config.yaml`, migrates SQLite, and serves `/health` + `/ready` (503 until any subscription is `ok`).

**Architecture:** pnpm workspace-of-one. Hono app with unauthenticated health routes. Zod schema matching spec §7. libsql file at `$DATA_DIR/codex-proxy.db`. CLI via `src/cli.ts`. No Codex SDK import in this phase.

**Tech Stack:** Node 22+, TypeScript 5 ESM, pnpm, Hono, `@libsql/client`, zod, Vitest.

**Spec:** [../specs/2026-09-16-codex-sdk-proxy-design.md](../specs/2026-09-16-codex-sdk-proxy-design.md) §6.1, §6.5 types, §6.9–6.10, §7, §13.

## Global Constraints

- Create the sibling repo **after owner approval**. Paths below are relative to that repo root (`codex-sdk-proxy/`).
- Example `config.yaml` must declare **both** `pro` and `enterprise` and every key in spec §7 (including should-have knobs with comments).
- Rejected keys (`subscription_aliases`, `teams`, `gemini`, `compression_*`, `copilot_*`, …) must fail Zod parse if present.
- `/health` always 200 when serving. `/ready` 200 iff ≥1 subscription status `ok`; this phase has no onboarded accounts so `/ready` is **503** — that is correct.
- No `codex exec`. No GitHub Copilot.
- Tests: `pnpm test` (Vitest). No live network.

---

## File Structure

- Create: `package.json`, `pnpm-lock.yaml`, `tsconfig.json`, `vitest.config.ts`
- Create: `config.yaml` (complete example)
- Create: `src/index.ts` (re-exports `main` from `cli.ts`; bin still `dist/cli.js`)
- Create: `src/canonical/types.ts`
- Create: `src/config/schema.ts`, `src/config/load.ts`
- Create: `src/store/db.ts`, `src/store/migrate.ts`
- Create: `src/http/app.ts`, `src/http/middleware.ts`
- Create: `src/cli.ts`
- Create: `src/provider/codex/health.ts` (in-memory statuses, all `pending`)
- Test: `tests/config.test.ts`, `tests/store.test.ts`, `tests/health.test.ts`, `tests/cli.test.ts`

---

### Task 1: Package skeleton + Vitest

**Files:**
- Create: `package.json`
- Create: `tsconfig.json`
- Create: `vitest.config.ts`
- Create: `src/index.ts` (re-exports `main` from `cli.ts`; bin still `dist/cli.js`)
- Test: `tests/smoke.test.ts`

**Interfaces:**
- Produces: `pnpm test` / `pnpm build` scripts. Binary name `codex-proxy` → `src/cli.ts`.

- [ ] **Step 1: Write the failing smoke test**

```ts
import { describe, it, expect } from "vitest";
import { readFileSync } from "node:fs";

describe("package", () => {
  it("names the binary codex-proxy", () => {
    const pkg = JSON.parse(readFileSync("package.json", "utf8"));
    expect(pkg.bin["codex-proxy"]).toBe("dist/cli.js");
    expect(pkg.type).toBe("module");
  });
});
```

- [ ] **Step 2: Run to verify it fails**

Run: `pnpm exec vitest run tests/smoke.test.ts`
Expected: FAIL (no package.json) or assertion fail.

- [ ] **Step 3: Minimal package.json + tsconfig**

```json
{
  "name": "codex-sdk-proxy",
  "version": "0.1.0",
  "type": "module",
  "bin": { "codex-proxy": "dist/cli.js" },
  "scripts": {
    "build": "tsc -p tsconfig.json",
    "test": "vitest run",
    "serve": "node dist/cli.js serve"
  },
  "engines": { "node": ">=22" }
}
```

`tsconfig.json`: `"strict": true`, `"module": "NodeNext"`, `"outDir": "dist"`, `"rootDir": "src"`.

- [ ] **Step 4: Run tests — PASS**

- [ ] **Step 5: Commit**

```bash
git add package.json tsconfig.json vitest.config.ts tests/smoke.test.ts
git commit -m "chore: scaffold codex-proxy package and vitest"
```

---

### Task 2: Canonical types

**Files:**
- Create: `src/canonical/types.ts`
- Test: `tests/canonical.test.ts`

**Interfaces:**
- Produces: exact types from the plan index (`SubscriptionName`, `PipelineContext`, `CanonicalRequest`, `CanonicalUsage`, `TargetId`, `AuthStatus`, `Effort`, `ToolChoice`, `LogOrigin`).

- [ ] **Step 1: Failing test**

```ts
import { describe, it, expectTypeOf } from "vitest";
import type { PipelineContext, SubscriptionName } from "../src/canonical/types.js";

describe("canonical types", () => {
  it("PipelineContext carries subscription and dropContinuity", () => {
    const ctx: PipelineContext = {
      subscription: "enterprise",
      keyId: "k1",
      dropContinuity: true,
      promptCacheKey: "enterprise:sess",
    };
    expectTypeOf(ctx.subscription).toEqualTypeOf<SubscriptionName>();
  });
});
```

- [ ] **Step 2: Run — FAIL (module missing)**

- [ ] **Step 3: Write `src/canonical/types.ts`** copying the index block plus:

```ts
export interface CanonicalMessage {
  role: "user" | "assistant" | "tool";
  parts: CanonicalPart[];
}
export type CanonicalPart =
  | { kind: "text"; text: string }
  | { kind: "image"; mediaType: string; data: string }
  | { kind: "image_url"; url: string }
  | { kind: "tool_use"; id: string; name: string; input: unknown }
  | { kind: "tool_result"; toolUseId: string; content: string }
  | { kind: "reasoning"; signature: string; encrypted?: string };
export interface CanonicalTool {
  name: string;
  description?: string;
  inputSchema: unknown;
}
```

- [ ] **Step 4: PASS + commit** `feat: add canonical IR types`

---

### Task 3: Config schema (complete example)

**Files:**
- Create: `src/config/schema.ts`
- Create: `src/config/load.ts`
- Create: `src/config/duration.ts`
- Create: `config.yaml`
- Test: `tests/config.test.ts`

**Interfaces:**
- Produces: `loadConfig(path: string): AppConfig`
- Produces: `parseDuration(s: string): number` — milliseconds; `"10m"` → `600000`; `"0"` / `"0s"` / ≤0 → `0`
- `AppConfig.subscriptions` is an array of `{ name: SubscriptionName; type: "chatgpt_codex"; plan?: "pro"|"enterprise"|"auto"; models: "auto"|string[]; concurrency_limit: number; rpm_limit: number }`
- Alias targets **on disk**: string `"pro:gpt-5.5"` **or** `{ target: TargetId; weight: number }`. **After `loadConfig`**, every element is `{ target: TargetId; weight: number }` (bare string → `{ target, weight: 1 }`). Phase 5 `resolveRoute` reads `t.target` / `t.weight` only — never a string.
- Reject unknown keys via Zod `.strict()` on the root, on `settings`, and on **each alias entry**. Nested discarded keys (`teams`, `gemini`, …) must throw, not strip.

- [ ] **Step 1: Failing tests**

```ts
import { describe, it, expect } from "vitest";
import { loadConfig } from "../src/config/load.js";
import { parseDuration } from "../src/config/duration.js";
import { writeFileSync, mkdtempSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";

function write(yaml: string) {
  const dir = mkdtempSync(join(tmpdir(), "cdx-"));
  const p = join(dir, "config.yaml");
  writeFileSync(p, yaml);
  return p;
}

describe("loadConfig", () => {
  it("loads the checked-in example with pro and enterprise", () => {
    const cfg = loadConfig("config.yaml");
    expect(cfg.subscriptions.map((s) => s.name).sort()).toEqual(["enterprise", "pro"]);
    expect(cfg.aliases["gpt"].targets.some((t) => "weight" in t && t.weight === 0)).toBe(true);
    expect(cfg.settings.affinity_idle_ttl).toBe("30m");
    expect(cfg.aliases["gpt-pro"].targets.every((t) => typeof t === "object" && "target" in t && typeof t.weight === "number")).toBe(true);
  });

  it("normalizes bare alias target strings to { target, weight: 1 }", () => {
    const cfg = loadConfig(write(`
subscriptions: [{ name: pro, type: chatgpt_codex, models: auto, concurrency_limit: 0, rpm_limit: 0 }]
aliases:
  gpt-pro:
    targets: [pro:gpt-5.5]
denylist: []
settings: { keepalive_interval: 10m, affinity_idle_ttl: 30m }
`));
    expect(cfg.aliases["gpt-pro"].targets).toEqual([{ target: "pro:gpt-5.5", weight: 1 }]);
  });

  it("parseDuration maps 10m to 600000 and 0s to 0", () => {
    expect(parseDuration("10m")).toBe(600_000);
    expect(parseDuration("0s")).toBe(0);
    expect(parseDuration("0")).toBe(0);
  });

  it("rejects teams on an alias entry", () => {
    expect(() =>
      loadConfig(write(`
subscriptions: [{ name: pro, type: chatgpt_codex, models: auto, concurrency_limit: 0, rpm_limit: 0 }]
aliases:
  gpt:
    targets: [pro:gpt-5.5]
    teams: [t1]
`)),
    ).toThrow(/teams|unrecognized/i);
  });

  it("rejects gemini surface and subscription_aliases", () => {
    expect(() =>
      loadConfig(write(`model_namespace_separator: ":"
subscriptions: [{name: pro, type: chatgpt_codex, models: auto, concurrency_limit: 0, rpm_limit: 0}]
aliases: {}
denylist: []
subscription_aliases: {}
settings: { keepalive_interval: 10m }
`)),
    ).toThrow(/subscription_aliases|unrecognized/i);
  });
});
```

- [ ] **Step 2: Run — FAIL**

- [ ] **Step 3: Implement Zod schema** matching spec §7 **including** `catalog_union_ttl`, `budget.*`, `debug_*` (should-have keys present; unused is OK). `debug_capture_bodies` parses but is **not** an on-switch. After parse, **normalize** every alias `targets[]` entry to `{ target: TargetId; weight: number }`. Implement `parseDuration` in `src/config/duration.ts`.

Copy the example YAML **keys and comments** from spec §7 into `config.yaml`. Replace illustrative alias target ids with the **P0.8 frozen model ids** from `docs/PHASE0-GO-NO-GO.md` (do not leave `gpt-5.5` if P0.8 lists something else). Schema unit tests may use any `pro:<id>` dummy string.

- [ ] **Step 4: PASS + commit** `feat: load dual-account file config with complete example`

---

### Task 4: Store migrations

**Files:**
- Create: `src/store/db.ts`
- Create: `src/store/migrate.ts`
- Test: `tests/store.test.ts`

**Interfaces:**
- Produces: `openStore(dataDir: string): Promise<Store>`
- `Store` exposes `exec`, `get`, `all` plus typed helpers added in later phases.
- Tables: `api_keys`, `usage_records`, `request_log`, `subscription_state` as spec §6.10. `request_log` columns do **not** include bearer, `encrypted_content`, or `thinking.signature`.

- [ ] **Step 1: Failing test**

```ts
import { describe, it, expect } from "vitest";
import { mkdtempSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { openStore } from "../src/store/db.js";

it("creates required tables without secret columns", async () => {
  const dir = mkdtempSync(join(tmpdir(), "cdx-db-"));
  const store = await openStore(dir);
  const log = (await store.all<{ name: string }>("PRAGMA table_info(request_log)")).map((c) => c.name);
  expect(log).toEqual(expect.arrayContaining([
    "request_id", "subscription", "session_id", "prompt_cache_key",
    "cache_read_tokens", "cache_write_tokens", "origin",
    "incoming_endpoint", "upstream_endpoint", "status",
  ]));
  expect(log).not.toContain("authorization");
  expect(log).not.toContain("encrypted_content");
  expect(log).not.toContain("thinking_signature");
  const usage = (await store.all<{ name: string }>("PRAGMA table_info(usage_records)")).map((c) => c.name);
  expect(usage).toEqual(expect.arrayContaining([
    "request_id", "subscription", "user", "device", "application", "surface",
    "requested_model", "actual_model", "input_tokens", "output_tokens",
    "cache_read_tokens", "cache_write_tokens", "status",
  ]));
});
```

- [ ] **Step 2: FAIL then implement migrate SQL**

`api_keys`: `id, hash, prefix, user, device, application, label, pin_subscription NULL, created_at, revoked_at`  
`subscription_state`: `name PRIMARY KEY, onboarded INTEGER, auth_generation INTEGER, plan TEXT NULL, updated_at`  
`usage_records`: `request_id, ts, user, device, application, surface, subscription, requested_model, actual_model, input_tokens, output_tokens, cache_read_tokens, cache_write_tokens, reasoning_tokens, ttft_ms, status`  
`request_log`: `request_id, ts, user, device, application, surface, subscription, session_id, prompt_cache_key, cache_read_tokens, cache_write_tokens, affinity_target, origin, status, error_type, incoming_endpoint, upstream_endpoint`

- [ ] **Step 3: PASS + commit** `feat: sqlite migrations for keys, usage, logs, subscription state`

---

### Task 5: Health routes + CLI serve

**Files:**
- Create: `src/provider/codex/health.ts`
- Create: `src/http/middleware.ts`
- Create: `src/http/app.ts`
- Create: `src/cli.ts`
- Test: `tests/health.test.ts`, `tests/cli.test.ts`

**Interfaces:**
- Produces:
  - `getAuthStatuses(): Array<{ name: SubscriptionName; status: AuthStatus; plan?: string }>`
  - `getStatus(name: SubscriptionName): AuthStatus`
  - `createApp(deps?: { store?: Store; fetchImpl?: typeof fetch; cfg?: AppConfig }): Hono` — no-arg still valid (Phase 1 health tests). `cfg` may be unread until Phase 5. Phase 2 passes `store`. Phase 3 `startServe` passes `{ store, fetchImpl, cfg }`. Phase 5 **adds optional** `breaker`, `affinity`, `sigStore`, `hmacKey`, `catalogLive` on the same object (do not remove `store`/`fetchImpl`/`cfg`).
  - `GET /health` → 200 `{ ok: true }`
  - `GET /ready` → 200 `{ ok: true }` iff some status `ok`, else 503 `{ ok: false, providers }`
  - `GET /providers/auth` → `{ providers: [...] }`
  - Middleware sets `X-Request-ID` (incoming or ulid)
  - `cli.ts` subcommands: `serve` only this phase; other verbs print “not implemented” **except** they must exist as stubs that exit 2 so Phase 2/3 can fill them: `login`, `reauth`, `logout`, `keys`, `subscriptions`, `usage`
  - `export async function main(argv: string[] = process.argv.slice(2)): Promise<number>` — tests call `await main([...])`; do **not** `spawnSync` `dist/cli.js` under `vitest run`

- [ ] **Step 1: Failing tests**

```ts
import { describe, it, expect } from "vitest";
import { createApp } from "../src/http/app.js";
import { setStatus } from "../src/provider/codex/health.js";

it("health is 200 and ready is 503 when both pending", async () => {
  const app = createApp();
  const h = await app.request("/health");
  expect(h.status).toBe(200);
  const r = await app.request("/ready");
  expect(r.status).toBe(503);
});

it("ready is 200 when one subscription is ok", async () => {
  setStatus("pro", "ok", "pro");
  const app = createApp();
  const r = await app.request("/ready");
  expect(r.status).toBe(200);
  const auth = await (await app.request("/providers/auth")).json();
  expect(auth.providers).toHaveLength(2);
});
```

- [ ] **Step 2: FAIL**

- [ ] **Step 3: Implement Hono app + `cli.ts serve`**

`serve` reads `CONFIG_PATH` (default `./config.yaml`), `PORT` (default 10001), `DATA_DIR` (default `./data`). CORS off. Body cap from `settings.max_request_body`. SIGINT/SIGTERM close the server.

`health.ts` starts both names at `pending`.

- [ ] **Step 4: PASS**

- [ ] **Step 5: Manual** `pnpm build && node dist/cli.js serve` then `curl localhost:10001/health` → `{"ok":true}`

- [ ] **Step 6: Commit** `feat: serve health, ready, and providers/auth`

**Phase 1 done when:** `pnpm test` green; example config loads; empty DB migrates; `/ready` 503 with no logins.

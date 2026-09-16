# Codex Proxy Phase 2 — API Keys

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Issue, list, and revoke `cdx_` data-plane keys; authenticate Anthropic routes with `x-api-key` or `Authorization: Bearer`.

**Architecture:** Hash-at-rest (SHA-256) in `api_keys`. Plaintext shown once on issue. Hono middleware loads the key and sets `c.set("apiKey", record)`. Health routes stay unauthenticated.

**Tech Stack:** Phase 1 stack + `node:crypto`.

**Spec:** [../specs/2026-09-16-codex-sdk-proxy-design.md](../specs/2026-09-16-codex-sdk-proxy-design.md) §6.2.

## Global Constraints

- Prefix `cdx_`. Never log plaintext. `pin_subscription` column exists; **enforcement is should-have** — do not 403 on pin mismatch in this phase.
- No expiry, no IP allowlists.
- Depends on Phase 1 `openStore`, `createApp`.

---

## File Structure

- Create: `src/keys/service.ts`, `src/keys/middleware.ts`
- Modify: `src/http/app.ts`, `src/cli.ts`
- Test: `tests/keys.test.ts`

---

### Task 1: Issue / list / revoke

**Files:**
- Create: `src/keys/service.ts`
- Test: `tests/keys.test.ts`

**Interfaces:**
- Consumes: `Store` from Phase 1
- Produces:
```ts
export interface IssuedKey {
  plaintext: string; // cdx_…
  token: string;     // same string as plaintext — Phase 5/6 harness uses issued.token
  id: string;
  prefix: string;    // first 8 chars after cdx_
}
export interface KeyRecord {
  id: string;
  prefix: string;
  user: string;
  device: string;
  application: string;
  label: string;
  pinSubscription: SubscriptionName | null;
  revokedAt: string | null;
}
export function issueKey(store: Store, attrs: {
  user: string; device: string; application: string;
  label?: string; pinSubscription?: SubscriptionName | null;
}): Promise<IssuedKey>
export function listKeys(store: Store): Promise<KeyRecord[]>
export function revokeKey(store: Store, id: string): Promise<void>
export function lookupByPlaintext(store: Store, token: string): Promise<KeyRecord | null>
```

- [ ] **Step 1: Failing tests**

```ts
import { describe, it, expect } from "vitest";
import { mkdtempSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { openStore } from "../src/store/db.js";
import { issueKey, listKeys, revokeKey, lookupByPlaintext } from "../src/keys/service.js";

async function fresh() {
  return openStore(mkdtempSync(join(tmpdir(), "cdx-k-")));
}

it("issues a cdx_ key shown once and looks up by hash", async () => {
  const store = await fresh();
  const issued = await issueKey(store, {
    user: "priyesh", device: "mbp", application: "claude-code", label: "dev", pinSubscription: null,
  });
  expect(issued.plaintext.startsWith("cdx_")).toBe(true);
  expect(issued.token).toBe(issued.plaintext);
  expect(await lookupByPlaintext(store, issued.plaintext)).toMatchObject({ user: "priyesh" });
  const listed = await listKeys(store);
  expect(listed[0]).not.toHaveProperty("plaintext");
  expect(JSON.stringify(listed)).not.toContain(issued.plaintext);
});

it("revoke makes lookup return null", async () => {
  const store = await fresh();
  const issued = await issueKey(store, {
    user: "u", device: "d", application: "claude-code", label: "", pinSubscription: null,
  });
  await revokeKey(store, issued.id);
  expect(await lookupByPlaintext(store, issued.plaintext)).toBeNull();
});
```

- [ ] **Step 2: Run — FAIL**

- [ ] **Step 3: Implement** `randomBytes(24).toString("base64url")` after `cdx_`. Store `sha256(plaintext)`. `IssuedKey.token === IssuedKey.plaintext`. Default `label: ""`, `pinSubscription: null` when omitted so Phase 5/6 `issueKey(store, { user, device, application })` typechecks.

- [ ] **Step 4: PASS + commit** `feat: issue list revoke hashed cdx_ keys`

---

### Task 2: Middleware + CLI

**Files:**
- Create: `src/keys/middleware.ts`
- Modify: `src/http/app.ts` (protect everything except `/health`, `/ready`, `/providers/auth`)
- Modify: `src/cli.ts` `keys issue|list|revoke`
- Test: extend `tests/keys.test.ts`

**Interfaces:**
- Produces: `keysMiddleware(store): MiddlewareHandler`
- Missing/invalid key on a protected route: HTTP 401 JSON `{ type: "error", error: { type: "authentication_error", message: "invalid api key" } }`
- Reads `x-api-key` first, else `Authorization: Bearer `

- [ ] **Step 1: Failing test**

```ts
it("rejects missing key on /anthropic with 401 envelope", async () => {
  const app = createApp();
  const res = await app.request("/anthropic/v1/models");
  expect(res.status).toBe(401);
  const body = await res.json();
  expect(body.error.type).toBe("authentication_error");
});

it("accepts x-api-key", async () => {
  const store = await fresh();
  const issued = await issueKey(store, { user: "u", device: "d", application: "claude-code", label: "", pinSubscription: null });
  const app = createApp({ store });
  const res = await app.request("/anthropic/v1/models", { headers: { "x-api-key": issued.plaintext } });
  expect(res.status).not.toBe(401);
});
```

Note: `/anthropic/v1/models` may 404 until Phase 5 — **not 401** is the assertion. `createApp()` with no args remains valid (Phase 1 health). Protected routes without a store (or with an empty store) are 401.

- [ ] **Step 2: Implement middleware + CLI**

```text
codex-proxy keys issue --user priyesh --device mbp --application claude-code
# prints plaintext once to stdout
```

- [ ] **Step 3: PASS + commit** `feat: authenticate data plane with cdx_ keys`

**Phase 2 done when:** issue/list/revoke work; health remains open; protected routes 401 without a key.

# Codex Proxy Phase 0 — Transport Spike (go/no-go)

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Freeze the unofficial Codex Responses wire (Pro **and** Enterprise) into fixtures, or stop the project.

**Architecture:** Throwaway capture in the **new** repo. No inference proxy yet. Output is `fixtures/codex/**` plus `docs/PHASE0-GO-NO-GO.md`. Phase 1+ treat those fixtures as the transport contract.

**Tech Stack:** Node 22, pnpm, `codex` CLI already installed on the owner machine, mitmproxy **or** `NODE_DEBUG`/`sslkeylog` **or** a 20-line `undici` dump wrapped around a one-shot `codex` chat. Prefer whatever already shows `chatgpt.com` POSTs on this laptop.

**Spec:** [../specs/2026-09-16-codex-sdk-proxy-design.md](../specs/2026-09-16-codex-sdk-proxy-design.md) §18 table P0.1–P0.11.

## Global Constraints

- New repo root, not `copilot-sdk-proxy`.
- Capture **twice**: ChatGPT Pro and ChatGPT Enterprise. Never mix `CODEX_HOME`.
- Do not commit access/refresh tokens. Redact `Authorization` and `chatgpt-account-id` in checked-in fixtures; keep a local unretracted copy in `$DATA_DIR` (gitignored).
- If P0.1 fails (no URL/headers), write `GO=no` and **stop**. There is no `api.openai.com` fallback.
- Do not call `thread.run()` except as a negative test that we will **not** use it.

---

## File Structure

- Create: `fixtures/codex/SCHEMA.md`
- Create: `fixtures/codex/pro/responses-turn1.http.json`
- Create: `fixtures/codex/pro/responses-turn2.http.json`
- Create: `fixtures/codex/enterprise/responses-turn1.http.json`
- Create: `fixtures/codex/enterprise/responses-turn2.http.json`
- Create: `scripts/capture-codex-trace.ts` (optional helper)
- Create: `docs/PHASE0-GO-NO-GO.md`
- Create: `.gitignore` entries for `fixtures/codex/**/*.secrets.json`

---

### Task 1: Fixture schema

**Files:**
- Create: `fixtures/codex/SCHEMA.md`

**Interfaces:**
- Produces: JSON shape every later transport test loads via `loadFixture(sub, name)`.

- [ ] **Step 1: Write SCHEMA.md**

```markdown
# Fixture schema

Each `*.http.json` file:

{
  "subscription": "pro" | "enterprise",
  "captured_at": "ISO-8601",
  "request": {
    "method": "POST",
    "url": "https://…",
    "headers": { "header-name": "value or REDACTED" },
    "body": { } 
  },
  "sse": [ { "event": "string|null", "data": "raw frame" } ],
  "usage": { "input_tokens": 0, "output_tokens": 0, "cached_tokens": 0, "cache_write_tokens": 0 },
  "notes": "P0.n outcomes"
}

`headers` MUST include every load-bearing name even if value is `REDACTED`.
`body` MUST be the exact Responses JSON (field order preserved).
```

- [ ] **Step 2: Commit**

```bash
git add fixtures/codex/SCHEMA.md
git commit -m "docs: freeze Codex fixture schema for Phase 0"
```

---

### Task 2: Capture Pro turn 1 + turn 2 (same session, same effort)

**Files:**
- Create: `fixtures/codex/pro/responses-turn1.http.json`
- Create: `fixtures/codex/pro/responses-turn2.http.json`

**Interfaces:**
- Consumes: owner Pro login in a **temporary** `CODEX_HOME=/tmp/codex-p0-pro`
- Produces: two fixtures; `prompt_cache_key` present or noted absent; `cached_tokens` on turn 2 recorded even if 0

- [ ] **Step 1: Isolated home**

```bash
export CODEX_HOME=/tmp/codex-p0-pro
mkdir -p "$CODEX_HOME"
codex login
# confirm this is the Pro plan in the CLI account display
```

- [ ] **Step 2: Capture one streaming Responses POST**

Use mitmproxy, Proxyman, or Codex debug logs. Save the POST URL, headers, JSON body, and SSE frames. Redact secrets. Write `responses-turn1.http.json`.

Must record whether these headers exist: `authorization`, `originator`, `openai-beta`, `chatgpt-account-id`, `user-agent`, `version`, `session-id`, `thread-id`, `cookie`. Record transport: **HTTP POST** vs WebSocket-only. If the capture is WS-only (HTTP 426 / no `/responses` POST), **GO=no**.

- [ ] **Step 3: Same session, same effort, longer follow-up**

Capture turn 2. Note `usage.input_tokens_details.cached_tokens`. If 0, still keep the fixture — that is a P0.3 data point, not a capture failure.

- [ ] **Step 4: Commit redacted fixtures only**

```bash
git add fixtures/codex/pro/*.http.json
git commit -m "test: add ChatGPT Pro Codex Responses fixtures"
```

---

### Task 3: Capture Enterprise turn 1 + turn 2

**Files:**
- Create: `fixtures/codex/enterprise/responses-turn1.http.json`
- Create: `fixtures/codex/enterprise/responses-turn2.http.json`

**Interfaces:**
- Consumes: `CODEX_HOME=/tmp/codex-p0-ent` — **different directory** from Task 2
- Produces: Enterprise fixtures; diff headers vs Pro listed in GO-NO-GO

- [ ] **Step 1: Second home**

```bash
export CODEX_HOME=/tmp/codex-p0-ent
mkdir -p "$CODEX_HOME"
# Prefer device-code so the Pro browser session is not reused
codex login
```

- [ ] **Step 2: Repeat capture**

Same two turns. Confirm `chatgpt-account-id` (or workspace id) **differs** from Pro. If it does not, stop and record a blocker (same identity backing both homes).

- [ ] **Step 3: Commit**

```bash
git add fixtures/codex/enterprise/*.http.json
git commit -m "test: add ChatGPT Enterprise Codex Responses fixtures"
```

---

### Task 4: Fill the P0 decision table

**Files:**
- Create: `docs/PHASE0-GO-NO-GO.md`

**Interfaces:**
- Produces: `GO=yes` or `GO=no` plus frozen values Phase 3 transport **copies**.

- [ ] **Step 1: Write the file**

Copy this table and fill every cell from the fixtures (no guesses).

P0.3 freeze: if the captures never include a `{subscription}:` prefixed body `prompt_cache_key`, freeze the **wire** key to the captured CLI shape (`prompt_cache_key` vs `session-id` equality). Do **not** leave Phase 4 on the spec default `{subscription}:{sessionId}` untested — that default misses cache and fails success criterion 6. If you can replay one extra POST with a prefixed key vs unprefixed on the same prefix, record both `cached_tokens` and apply spec §18 (drop prefix on the wire when prefixed is 0 and unprefixed is >0).

```markdown
# Phase 0 go/no-go

**Verdict:** GO=yes | GO=no
**Date:**
**Owner ToS accepted:** yes/no

| Id | Frozen value | Result |
|---|---|---|
| P0.1 URL | | |
| P0.1 transport | HTTP POST / WS-only / both | |
| P0.1 headers (names) | | |
| P0.1 session-id == prompt_cache_key? | | |
| P0.2 store / include | | |
| P0.2 blob bytes (approx) | | |
| P0.3 prompt_cache_key present | | |
| P0.3 turn2 cached_tokens | | |
| P0.3 prefixed vs unprefixed key hits | | |
| P0.4 prompt_cache_options.ttl | present / omitted / 400 | |
| P0.5 tokenizer | o200k_base vs recorded input_tokens ±5% | |
| P0.6 image | not attempted / 200 / 400 phrase | |
| P0.7 429 shape | none seen / Retry-After= / x-codex-reset-at= | |
| P0.8 Pro vs Ent header diff | | |
| P0.8 model ids present | pro=  enterprise= | |
| P0.8 maxContextTokens | pro=  enterprise= | |
| P0.9 temperature in body? | | |
| P0.10 login path used | SDK / `codex login` | |
| P0.10 auth store | file / keyring / auto | |
| P0.11 reasoning.summary auto | present / omitted / 400 | |
| P0.12 catalog GET URL | captured URL / not captured | |

Fallbacks applied (from spec §18):
-
```

- [ ] **Step 2: Tokenizer check**

Using the turn-1 `instructions`+`input`+`tools` text, count with `tiktoken` `o200k_base`. Write `fixtures/codex/tokenizer.json`:
```json
{ "mode": "o200k_match" }
```
If `|count - usage.input_tokens| / usage.input_tokens > 0.05`, set `"mode": "unscaled_local"` and document last-seen-per-session on the Phase 5 `count_tokens` route. Freeze the **exact model id strings** seen on Pro and Enterprise (do not assume `gpt-5.5` on both).

- [ ] **Step 3: Negative test note**

Record that `codex exec` / SDK `thread.run()` is **out of scope**; do not build the proxy on it even if capture was easier that way.

- [ ] **Step 4: Commit**

```bash
git add docs/PHASE0-GO-NO-GO.md fixtures/codex/tokenizer.json
git commit -m "docs: record Phase 0 Codex transport go/no-go"
```

`fixtures/codex/tokenizer.json` is a **committed** artifact (`o200k_match` or `unscaled_local`). Phase 5 `count_tokens` reads it; do not leave it untracked.

**Stop if GO=no.** Do not open Phase 1.

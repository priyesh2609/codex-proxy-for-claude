# Codex SDK Proxy — Product Requirements and Design

**Status:** design complete, awaiting owner review (no implementation)
**Date:** 2026-09-16
**Classification:** [../2026-09-16-codex-sdk-proxy-feature-classification.md](../2026-09-16-codex-sdk-proxy-feature-classification.md)
**Inventory source:** `copilot-sdk-proxy` branch `design/copilot-sdk-proxy` (Claude Code–working line)
**Implementation home:** a **new TypeScript repository**. This document is the handoff. Do not add a Codex proxy runtime to `copilot-sdk-proxy`.
**Revision:** 2026-09-16 — dual-account Pro+Enterprise; Codex-shaped Responses; **A1–A13 pass 4** (H1–H5 + mediums). **Pass 5 (feasibility fold-in):** HTTP vs WS stop; freeze `session-id`/`thread-id`; cache-key prefix is P0.3-gated; file `auth.json` not Auto/keyring; `[1m]` only if live max ≥ 1M.

---

## 1. One-sentence product

A self-hosted TypeScript process that exposes an **Anthropic-compatible HTTP API** (and optionally OpenAI) so **Claude Code** can run against **ChatGPT Pro and ChatGPT Enterprise** instead of a GitHub Copilot subscription.

Claude Code remains the agent. The proxy is a model backend with **two isolated Codex accounts**: pin traffic to one, or overflow to the other when a circuit opens.

---

## 2. Locked product shape

Three approaches were considered. Only A is in scope.

| | Approach | Verdict |
|---|---|---|
| **A** | Protocol proxy: Claude Code `/v1/messages` → translate → Codex **Responses** HTTP, authenticated with ChatGPT OAuth | **Chosen** |
| B | Agent-behind-agent: each Messages request becomes `@openai/codex-sdk` `thread.run()` / `codex exec` | **Rejected** |
| C | Hybrid: spawn Codex with `deny_all` / no sandbox and pretend it is an LLM | **Rejected** |

**Why A.** Today's Copilot proxy is a protocol gateway over **raw HTTP LLM APIs**, not a Copilot SDK. Claude Code sends Anthropic Messages (tools, thinking, streaming). Nesting the Codex **agent** behind that would run two agents, let Codex touch the filesystem, and break the Messages contract.

**Why not the SDK on the hot path.** `@openai/codex-sdk` is a thin wrapper that spawns `codex exec --experimental-json`. That is an agent runtime (command execution, file changes, MCP, todos). Independent wrappers (llm-cli-proxy, openai-oauth) already avoid `codex exec` for Codex because `exec resume` re-injects the system prompt and multiplies tokens.

**How the TypeScript SDK is used anyway** (owner constraint: Codex has no Go SDK):

1. **Auth lifecycle, twice** — ChatGPT login, device-code, account, logout, token refresh. Each subscription has its own `CODEX_HOME` (`$DATA_DIR/subscriptions/<name>`). If a given SDK release lacks device-code, the proxy shells out to `codex login` with that `CODEX_HOME` and then reads that auth file.
2. **Model list, per account** — SDK `models()` intersected with **that** account's plan; fallback is Codex's shipped `models.json` filtered by plan. Pro and Enterprise catalogs are stored and refreshed independently.
3. **Never** `startThread()` / `run()` / `runStreamed()` on inference.

Hot-path transport is HTTPS to the Codex Responses backend using **that subscription's** OAuth access token and account headers (commonly `https://chatgpt.com/backend-api/codex` with `POST /responses`). **Phase 0 is a go/no-go spike** (§18): freeze fixtures from two live traces (Pro and Enterprise). If that backend is unreachable, header-incomplete, or ToS-blocked, **v1 does not ship** — there is no official `api.openai.com` fallback in this product (that would bill API keys, not the ChatGPT subscription). Owner accepts unofficial-client risk before Phase 1. **Account headers from Pro must never be sent on an Enterprise request and vice versa.** Each subscription uses its **own** HTTP client (no shared default header bag).

---

## 3. Success criteria

v1 is done when all of the following are true on a machine with **both** a ChatGPT Pro login and a ChatGPT Enterprise login:

1. Operator runs `login --subscription pro` and `login --subscription enterprise` (two auth files, two `CODEX_HOME`s), issues a `cdx_…` key, starts `serve`.
2. `/providers/auth` shows two rows; one `needs-reauth` does not flip the other to failed.
3. **Pin:** Claude Code at `http://127.0.0.1:<port>/s/enterprise/anthropic` only ever forwards with the Enterprise token. Same for `/s/pro/anthropic`.
4. **Pinned aliases** on bare `/anthropic`: `gpt-pro` and `gpt-ent` each hit only their account.
5. **Overflow:** alias `gpt` with a standby target fails over to the other account on 429/open circuit, then sticks that Claude Code session to the new target; thinking signatures from the old account are not sent to the new one.
6. A real turn on each pin streams: assistant text, `tool_use` / `tool_result`, thinking summaries. **Cache hit (`cache_read_input_tokens > 0`) is required on turn 2 only when session, effort, tools, and model-visible prefix are unchanged.** A Claude Code effort change is an **expected miss** (OpenAI prefix includes `reasoning.effort`). Document this in the README so operators do not treat it as a proxy bug.
7. Claude Code compaction can fire before a raw “exceeds the context window” when the alias is 1M-eligible (scaled usage).
8. Usage rows are separable by `subscription` (`pro` vs `enterprise`) and include cache read/write.
9. Aborting a turn: client sees **HTTP 499** with Anthropic error `client_canceled`; log origin `client`; **no** breaker strike.
10. `GET /health` is 200 whenever the process is serving. `GET /ready` is 200 iff **≥1** subscription is `ok` (one dead account must not take the process down).
11. No GitHub Copilot credential is required. Logging into Enterprise does not overwrite Pro's auth file.
12. Phase 0 spike passed (or owner signed the no-go).

**Non-goals for v1:** Gemini, compression **sidecar**, claude-mem, React console, magic-link/RBAC, Copilot AI-credit billing, Grafana, host lifecycle, `/t/{team}` path scopes, weighted rings (should-have), request replay, embeddings, multi-vendor providers, sharing one `~/.codex/auth.json` across both accounts, running Codex agent tools (web_search, sandbox, apply_patch), OpenAI `/responses/compact`.

---

## 4. Users and environment

- **Primary user:** Priyesh, running Claude Code locally (and later on a LAN host).
- **Accounts:** ChatGPT **Pro** (personal) and ChatGPT **Enterprise** (work). Different SSO, catalogs, rate limits, and (likely) acceptable-use boundaries.
- **Client:** Claude Code Harness only for must-have. OpenAI SDK clients are should-have.
- **Topology:** single Node process, single host, SQLite, **two** on-disk auth trees. File-mode YAML config. No second control-plane binary.

---

## 5. Architecture

```
Claude Code                         Codex SDK Proxy                         Upstream
───────────                         ───────────────                         ────────
POST /s/enterprise/anthropic/...    API key
  or /s/pro/anthropic/...           optional key.pin_subscription
  or /anthropic/... + alias         parse Anthropic → IR
                                    alias → target set
                                    /s/{sub} intersects targets with that sub
                                    affinity (multi-target only)
                                    per-target breaker
                                    token + account headers for THAT sub
                                         ├─ pro auth.json ──────► Codex Responses (Pro)
                                         └─ enterprise auth.json ► Codex Responses (Enterprise)
                                    Responses → Anthropic SSE
                                    meter (dimension = subscription)
```

Default operator layout:

| Claude Code profile | Base URL | Alias | Account |
|---|---|---|---|
| Work | `http://127.0.0.1:10001/s/enterprise/anthropic` | `gpt-ent` (or any alias still in Enterprise after pin) | Enterprise only |
| Personal | `http://127.0.0.1:10001/s/pro/anthropic` | `gpt-pro` | Pro only |
| Overflow (optional) | `http://127.0.0.1:10001/anthropic` | `gpt` (Pro primary, Enterprise standby) | Failover |

**Process model:** one TypeScript binary/command (`codex-proxy` working name) with subcommands `serve`, `login`, `reauth`, `keys`, `subscriptions health`, and should-have `debug`.

**Dependency rule:** `@openai/codex-sdk` is imported only from `src/provider/codex/auth.ts` (and tests). The forwarder (`transport.ts`) speaks HTTP(S) + SSE. This keeps the hot path testable with fixtures and prevents accidental `thread.run()`.

---

## 6. Components (module boundaries for a later implementation split)

Each unit has one job, a public interface, and listed dependencies. A later writing-plans pass should map one implementation plan (or parallel plan) per unit.

### 6.1 `http` — listener and middleware

- **Does:** bind port; CORS off; `X-Request-ID`; body size cap; graceful shutdown on SIGINT/SIGTERM.
- **Routes (unauthenticated):** `GET /health` → `{ok:true}`; `GET /ready` → 200 `{ok:true}` iff ≥1 subscription `ok`, else 503 `{ok:false, providers:[…]}`; `GET /providers/auth` → `{providers:[{name, status, plan?}]}` (`plan` from last `account()`; omit if unknown — fail open).
- **When status becomes `ok`:** (1) successful `login`/`reauth` for that name; (2) `serve` start: if `auth.json` exists, one token refresh/probe — `ok` or `needs-reauth`; missing file → `pending`. Keep-alive keeps `ok` or flips `needs-reauth`. Restart must not leave an onboarded account stuck at `pending` forever (that would make `/ready` 503 after every reboot).
- **Use:** `serve` starts it.
- **Depends on:** `keys` middleware, `surface`.

### 6.2 `keys` — data-plane credentials

- **Does:** issue/list/revoke `cdx_` keys; store SHA-256 hash; plaintext shown once; attributes `user`, `device`, `application`, `label`.
- **Use:** CLI `keys issue --user … --device … --application claude-code`; middleware reads `x-api-key` / `Authorization: Bearer`.
- **Depends on:** `store`.
- **Does not:** expiry, IP allowlists.
- **Should-have:** `pin_subscription` on the key (`pro` | `enterprise`). When set, the request is treated as `/s/{that sub}` even on bare `/anthropic`. Conflict with a path pin to the other sub → 403.

### 6.3 `surface/anthropic` — Claude Code wire

- **Does (must):**
  - `POST /anthropic/v1/messages` **stream and non-stream** (non-stream = same event pipeline, buffered).
  - `POST /anthropic/v1/messages/count_tokens` (required; local tokenizer; same 1M scale as completed usage).
  - `GET /anthropic/v1/models` and `GET /anthropic/v1/models/{id}` — aliases only. Each object: `{type:"model", id, display_name, created_at, max_input_tokens, max_tokens, capabilities}` where `capabilities.context_management` is all-false, and other unknown capability flags default false. `max_input_tokens` = min live `MaxInputTokens` across **that alias's filtered targets** (missing targets skipped, not zeroed). `max_tokens` = min `MaxOutputTokens` similarly.
  - Auto **`{alias}[1m]`** extra list entry when every currently resolved target has `MaxContextTokens >= 1_000_000`. Inference accepts both `alias` and `alias[1m]`; **strip `[1m]` before routing/upstream**. OpenAI surface (if enabled) never lists `[1m]`.
  - Native Anthropic error envelope. Mount the same chain at `/s/{sub}/anthropic/…`.
- **Strip list (drop, never forward):** `context_management`, `diagnostics`, `diagnostic`, `anthropic-beta` **header**, `mcp_servers`, `metadata` (unless later proven required), `top_k`. `cache_control` nested fields: noted then dropped (do not reorder tools/messages while dropping). `stop` / `stop_sequences` / `temperature` / `top_p`: keep in IR; **omit on outbound Responses** (GPT-5.x 400). Unknown top-level keys: drop.
- **Content blocks:** `text`, `image` (base64 **or** `url` forwarded as a Responses input image item — do not download), `tool_use`, `tool_result`, `thinking` (signature). `document` / `redacted_thinking`: drop with a request_log flag; do not 500.
- **Images:** forward when present. If upstream 400s with a model-capability phrase, return Anthropic 400 `invalid_request_error` and log `image_unsupported` — do not retry as text-only (that would silently drop user content).
- **Abort:** if the client disconnects, stop upstream, persist `client_canceled`, respond **499** if the socket is still writable; never strike the breaker.
- **Pin rule:** when `/s/{sub}` is present, drop every alias target not in `{sub}`. If no targets remain, 404. Never fail over to the other subscription on this path.
- **Use:** Claude Code `ANTHROPIC_BASE_URL` (bare or `/s/pro` / `/s/enterprise`).
- **Depends on:** `router`, `translate`, `catalog`.

### 6.4 `surface/openai` (should-have)

- **Does:** `/openai/v1/responses`, `/openai/v1/chat/completions`, `/openai/v1/models`.
- **Depends on:** same as Anthropic. No embeddings route.

### 6.5 `canonical` — IR

Leaf package. Shapes:

- `Request`: `model`, `stream`, `system`, `messages`, `tools`, `toolChoice`, `maxTokens`, `effort`, `sessionId`, `parallelToolCalls`.
- `PipelineContext` (not client-visible): `subscription`, `keyId`, `dropContinuity`, `promptCacheKey`. Translate **must** take this object — no side channel.
- `Part`: text | image | tool_use | tool_result | reasoning (signature + **encrypted** opaque handle).
- `ToolChoice`: `auto` | `none` | `required` | `{name}` — pass through to Responses `tool_choice` (map Anthropic `any` → `required`). Unknown values → `auto`.
- `Event`: message/block start-delta-stop, usage, error.
- `Usage`: `inputTokens`, `outputTokens` (includes reasoning as a subset, never an addend), `cacheReadTokens`, `cacheWriteTokens`, `reasoningTokens`.

### 6.6 `translate` — Anthropic ↔ Responses (Codex-shaped)

Fixed v1 pipeline. Upstream JSON must match Codex CLI's Responses client. Caching rules: classification §0.1.

1. Inbound Anthropic JSON → IR (effort from `thinking` / `output_config.effort`; `sessionId` from `x-claude-code-session-id`; images as parts; `toolChoice` from `tool_choice`). Strip list in §6.3 after parse. Note `cache_control` breakpoints then drop those fields.
2. `ReasoningLayer` — drop empty thinking. Effort (first match wins):
   - `output_config.effort` if one of `none|low|medium|high|xhigh|max` (`max` → `xhigh`)
   - else `thinking.type == "adaptive"` → `medium`
   - else `thinking.type == "enabled"` without effort → `medium`
   - else `thinking.type == "disabled"` or absent → omit `reasoning` (no effort)
   - unknown effort string → Anthropic 400 `invalid_request_error` (no upstream)
   When effort is set, send `reasoning: { effort, summary: "auto" }` (P0.11: omit `summary` if the backend 400s).
3. `SignatureLayer` — HMAC-SHA256 hex of UTF-8 bytes `{subscription}:{sha256hex(encrypted_reasoning)}` with the persistent key (§7). Not JSON. Client-visible `thinking.signature` is **only** that hex. The encrypted blob is **never** in the Anthropic payload and **never** in `request_log`.
4. `SigStore` (**must-have**, process memory, TTL = `affinity_idle_ttl`): map HMAC → `{subscription, encrypted_reasoning}`. Lookup **by HMAC only** (never a session-id index). On turn N+1, if the last assistant `thinking.signature` is present, look up the blob and attach it as a Responses `input` reasoning item (`encrypted_content`). HMAC wrapper bytes **must not** appear in `instructions` / `input` / `tools`. Missing/expired/wrong-sub HMAC, **or missing signature key** → drop thinking continuity (new turn, still valid) and log `thinking_continuity_miss`. Router affinity-repin sets `dropContinuity=true`. **Never** send `previous_response_id` unless a Phase-0 fixture proves the backend requires it **and** `store` is true — default is `store: false`.
5. `ToolNameLayer` — escape tool names for Responses (`[^a-zA-Z0-9_-]` → `_` + collision suffix); unescape on the way back. `parallel_tool_calls: true` unless the resolved model's catalog flag `use_responses_lite` is true **or** (if the catalog omits the flag) the model id contains `lite`. Fixture-lock from that account's Phase 0 catalog. Map `tool_choice`.
6. `CacheKeyLayer` — body `prompt_cache_key` **and** outbound headers `session-id` + `thread-id` (hyphenated; Codex CLI: ChatGPT cache affinity is the **session-id header**, and the body key is kept equal to it).
   - Default **until P0.3 says otherwise:** body key = `{subscription}:{sessionId}` where `sessionId` is **this request's** `x-claude-code-session-id` (subagent = child id; **do not** inherit parent). Fallback `{subscription}:key:{sha256hex(keyId).slice(0,12)}`. Headers `session-id`/`thread-id` = the **unprefixed** Claude session UUID (or the same fallback token without `{subscription}:`).
   - **P0.3 fallback:** if prefixed body keys miss (`cached_tokens` always 0) and unprefixed body key **equal to** `session-id` hits, drop the subscription prefix **on the wire**. Keep `{subscription}` in logs, HMAC, and affinity only. Different OAuth accounts still isolate caches.
   - **Should-have:** `prompt_cache_options.ttl` only if the Codex-CLI fixture includes it; if live 400 or the CLI struct omits it, omit forever. v1 must-have is `prompt_cache_key` + header affinity + prefix stability, not TTL.
7. Outbound IR → Responses with **frozen field order** from the Codex fixture (`instructions`, `input`, `tools`, `tool_choice`, `reasoning`, `prompt_cache_key`, `parallel_tool_calls`, `store`, `include`). `instructions` = concatenate Anthropic `system` string or text-block `.text` in order; drop `cache_control` on those blocks; do not inject HMAC/signatures. Preserve tool/message order. Omit `temperature` / `top_p` / `max_output_tokens` / `max_tokens` on GPT-5.x (400).
8. Responses SSE → Anthropic SSE required events: `message_start`, `content_block_start` / `delta` / `stop` (text, `thinking`, `tool_use` with `input_json_delta` for arguments), `message_delta` (stop_reason + usage), `message_stop`.
   - `stop_reason`: tool calls present → `tool_use`; Responses `max_output_tokens`/incomplete → `max_tokens`; otherwise `end_turn`. Never omit `stop_reason` on `message_delta`.
   - Encrypted reasoning is never shown; only `reasoning.summary` text becomes `thinking` deltas. Non-stream: buffer the same events into one JSON. Unknown Responses event types: ignore + log once.
9. Usage: `cached_tokens` → `cache_read_input_tokens`; `cache_write_tokens` → `cache_creation_input_tokens`; fresh input = total − read − write (clamp ≥ 0). Missing write field → write=0.
10. 1M scaling when the **requested** model id ends with `[1m]` **or** the alias advertised `[1m]` and Claude Code sent that id: `ceil(x * 1_000_000 / MaxInputTokens)` on each disjoint prompt component, client-facing only. DB stores raw provider tokens. Same ratio on `/count_tokens`. If `MaxInputTokens` is unknown, skip scaling (log once).

`count_tokens`: local tokenizer **frozen in Phase 0** (default `o200k_base`). No upstream call. Fixture: local count vs one recorded Responses `usage.input_tokens` on the same prefix must be within ±5%. If P0.5 fails: prefer last-seen provider total for **that session**; if the session has no last-seen (first compaction probe), return the **unscaled local count** — never 0, never undefined, never a second tokenizer.

Prefix-stability (tested): diagnostics/`X-Request-ID`/`thinking.signature` HMAC bytes must not change the SHA-256 of the **model-visible** prefix (`instructions` + `input` + `tools` + `reasoning.effort` + **ciphertext** `encrypted_content` as sent upstream). Overflow failover must change the **account** on the wire (different bearer / `chatgpt-account-id`); if P0.3 kept the `{subscription}:` body prefix, that segment must change too. Effort change **must** change prefix SHA (expected cache miss).

### 6.7 `router` + `resilience`

- Resolve **alias only** (no client-supplied `subscription:model`).
- Apply filters in order: surface allowlist → `/s/{sub}` target intersect (if present) → **catalog membership** (target model id must exist in **that** subscription's live catalog; missing = ineligible, not borrowed from the sibling) → denylist → drop aliases with zero remaining targets.
- **Single-target alias:** that target or 404/open-circuit exhaustion. No affinity.
- **Multi-target alias (overflow):**
  - **v1 must:** even-pick among **closed** positive-weight targets (equal/omitted weights). **Should-have:** SWRR when weights are unequal.
  - `weight: 0` = standby: used only when every positive-weight target is open/ineligible.
  - Circuit breaker is **per `subscription:model`**, not per alias. Pro 429 does not open Enterprise.
- **Affinity (multi-target only):** key = `x-claude-code-session-id` (required for stickiness; if missing, pick without stickiness). Store `session → target` in process memory with idle TTL. On read, if the pinned target's circuit is open, invalidate, pick another healthy target, and **do not** reuse the previous thinking handle.
- Exhaustion: 429 with `Retry-After` if all remaining targets are open due to rate limit; 503 otherwise. Zero extra upstream calls after exhaustion.
- Retry within one HTTP request: on 429/5xx from the chosen target, strike that breaker and try the next healthy target in the **filtered** set (overflow aliases only). `/s/{sub}` never retries onto the other account. **Non-429 4xx** (including image capability 400): no strike, no overflow retry, map per §9.
- **Auth dead (`needs-reauth` / 401 after one refresh):** treat that subscription as **ineligible** (like an open circuit) for overflow picks. Pin path: Anthropic **401** `authentication_error` after the one-shot refresh, **no** cross-sub failover, **no** breaker strike. Sibling unaffected. Not metered.
- **Local RPM/concurrency exhausted:** same ineligibility as an open circuit for overflow; pin returns 429 without striking the ChatGPT breaker (see §6.11).

### 6.8 `provider/codex`

- `auth.ts` — SDK/CLI login with `CODEX_HOME=$DATA_DIR/subscriptions/<name>`. Tokens at `<that dir>/auth.json` mode **0600**. Force **file** credentials for proxy homes (not Codex Auto/keyring). `--import-default-codex-home` copies `~/.codex/auth.json` into **one** subscription, writes dest **0600**, and refuses if the SHA of that file is already imported by the other **or** if the source home has no file (tokens only in keyring). Also refuse if JWT `chatgpt_account_id` / `account_id` already belongs to the sibling. Login/reauth/models() that need the SDK **spawn a child** with `CODEX_HOME` set — do not toggle `process.env.CODEX_HOME` on the long-lived `serve` process. Cookie jars are **per HTTP client**, never process-global.
- `session.ts` — **per-subscription** access-token cache, refresh skew, single-flight lock, 401 one-shot retry. Two subscriptions ⇒ two locks.
- `catalog.ts` — list models **for that account only** using **`clientFor(name)`** (same per-sub HTTP bag as transport); refresh on keep-alive; never copy Pro's catalog into Enterprise. Persist `{id, MaxInputTokens, MaxOutputTokens, MaxContextTokens}` per subscription (source: SDK `models()` plus fixture-locked static table for ids the SDK omits). Missing max → skip `[1m]` and skip scaling. Do **not** advertise `{alias}[1m]` unless **live** `MaxContextTokens >= 1_000_000` (shipped Codex windows as of 2026-09 are 272k–872k).
- `transport.ts` — **one HTTP client (or header bag) per subscription**, never a process-global default. `POST` Responses with **that** bearer and **that** `chatgpt-account-id`; SSE parse; abort signal from the HTTP client disconnect. Fixture tests must assert headers cannot leak across subscriptions. Always send `store: false` and `include: ["reasoning.encrypted_content"]`. v1 is **HTTP SSE only**. If Phase 0 traces are WebSocket-only (HTTP 426 / no HTTP POST), **GO=no** — do not invent a WS client in v1.
- `health.ts` — `pending` | `ok` | `needs-reauth` | `unknown` per name. Keep-alive probes **each** onboarded subscription **via that subscription's HTTP client**. Default 10m, **immediate probe on serve start** for each existing `auth.json`, `<=0` disables keep-alive only (boot probe still runs). One probe failure WARNs with the subscription name and does not mark the sibling `unknown`. Plan label from last successful `account()` is stored in `subscription_state.plan` (nullable).

Required upstream identity: copy **header names from the two HTTP traces**, not from docs or community wrappers. Candidate names to **record** (include if present, omit if absent): `originator`, `User-Agent`, `version`, `chatgpt-account-id`, `session-id`, `thread-id`, `Authorization`. Copy `OpenAI-Beta` **only if both HTTP traces have it** (current Codex CLI sets it on WebSocket, not proven on HTTP). Do not send `anthropic-*` or `x-claude-code-*` upstream. Always send `session-id` and `thread-id` when the Claude session header exists (unprefixed UUID). This is the ChatGPT analog of Copilot's mandatory editor header set.

### 6.9 `config`

File YAML at `CONFIG_PATH` (default `./config.yaml`). Load at start. Graph (subscriptions, aliases, denylist, separator) requires restart in v1. Scalar env overrides: `PORT`, `DATA_DIR`, `CONFIG_PATH`, `MAX_REQUEST_BODY`, `SIGNATURE_KEY`.

The checked-in example **must declare both `pro` and `enterprise`**. A one-subscription file remains valid YAML for tests, not for the owner's deploy. `subscriptions[].models` is `"auto"` **or** a string array; array is intersected with that account's live catalog; `[]` means no eligible models (aliases targeting that sub 404).

Every v1 property appears in the example config (see §7). Discarded llm-gateway keys **must not** appear.

### 6.10 `store` (SQLite)

Tables for v1:

- `api_keys` (id, hash, prefix, user, device, application, label, pin_subscription nullable, created_at, revoked_at)
- `usage_records` (request_id, ts, user, device, application, surface, **subscription**, requested_model, actual_model, tokens…, timings, status)
- `request_log` (request_id, ts, user, device, application, surface, **subscription**, session_id, **prompt_cache_key**, **cache_read_tokens**, **cache_write_tokens**, affinity_target nullable, origin, status, error_type, **incoming_endpoint**, **upstream_endpoint**). **Never store:** bearer, refresh token, `encrypted_content`, `thinking.signature`, raw upstream/downstream bodies. Those belong only in the should-have debug capture path with redaction (§11).
- `subscription_state` (name, onboarded, auth_generation, plan nullable, updated_at)
- `affinity_pins` is **not** a table (process memory only)

No Postgres. No `notification_channels`, `pricing_prices`, `admin_sessions`.

### 6.11 `meter` + `ratelimit`

- Meter only after a forward that produced provider usage. Not metered: 401/403/404 before forward, 499 abort, `needs-reauth`.
- CLI `usage summary` (must): split by `subscription` **and by `actual_model` within each subscription**; cache-hit ratio = sum(cache_read) / sum(input) per sub (0 if input=0).
- Global concurrency and RPM from config; 0 = unlimited.
- **Must:** per-subscription `concurrency_limit` / `rpm_limit` (independent counters for `pro` and `enterprise`).
- **Local limiter vs overflow:** if `acquire(sub)` fails, that subscription is **ineligible** (like an open circuit) for overflow picks. Pin path: Anthropic 429 + `Retry-After`, **no** upstream call, **no** breaker strike (this is our limiter, not ChatGPT). Sibling may still be acquired.
- Should-have: per-key caps; per-key `pin_subscription`; per-subscription token-window budget; global token budget (`unit: tokens`, `action: block|warn`).

### 6.12 `cli`

Must: `serve`, `login --subscription <pro|enterprise>`, `reauth --subscription <name>`, `logout --subscription <name>` (delete that `CODEX_HOME` auth.json + mark not onboarded; sibling untouched), `keys issue|list|revoke`, `subscriptions health` (two rows + breaker summary + plan label), `usage summary` (split by subscription **and actual_model** + cache-hit ratio).
`login` without `--subscription` is an error (do not guess Pro vs Enterprise).
Should: `debug on|off|status`.
After login, if `account().plan` disagrees with `subscriptions[].plan` in YAML, **WARN and continue** (hint is not a hard gate). `plan: auto` / omitted = no check.

---

## 7. v1 configuration schema (complete)

This is the full property set for v1. The new project's example `config.yaml` must show every key (same rule as llm-gateway).

```yaml
model_namespace_separator: ":"

subscriptions:
  - name: pro
    type: chatgpt_codex
    plan: pro                    # optional hint for models.json filter; auto if omitted
    models: auto                 # or [gpt-5.5]; list ∩ live catalog; [] = no targets for that sub
    concurrency_limit: 0
    rpm_limit: 0
  - name: enterprise
    type: chatgpt_codex
    plan: enterprise
    models: auto
    concurrency_limit: 0
    rpm_limit: 0

aliases:
  gpt-pro:
    display_name: "GPT (Pro)"
    targets: ["pro:gpt-5.5"]     # hard pin
    surfaces: [anthropic]
  gpt-ent:
    display_name: "GPT (Enterprise)"
    targets: ["enterprise:gpt-5.5"]
    surfaces: [anthropic]
  gpt:
    display_name: "GPT (overflow)"
    targets:
      - target: "pro:gpt-5.5"
        weight: 1                # primary
      - target: "enterprise:gpt-5.5"
        weight: 0                # standby until Pro circuit opens
    surfaces: [anthropic]
    # no teams key

denylist: []

settings:
  keepalive_interval: 10m
  models_refresh: 1h
  catalog_union_ttl: 6h          # should-have; unused until catalog-union ships
  debug_max_window: 1h           # should-have debug
  debug_capture_bodies: false    # display only; real switch is env DEBUG_CAPTURE_BODIES
  debug_body_max_bytes: 4096     # should-have
  max_request_body: 10485760
  breaker_strike_threshold: 5
  circuit_open_ms: 5000
  circuit_half_open_probes: 1
  circuit_close_successes: 1
  circuit_backoff_factor: 2
  circuit_max_open_ms: 120000
  circuit_jitter_fraction: 0.15
  affinity_idle_ttl: 30m         # multi-target aliases only (must)
  log_format: auto
  usage_retention: 13152h
  log_retention: 720h
  rate_limits:
    global_concurrency: 0
    global_rpm: 0
  budget:                        # should-have token budget; 0 amount = off
    unit: ""
    amount: 0
    window: monthly
    action: block
```

**Env-only (never YAML):** `PORT` (default 10001), `DATA_DIR`, `CONFIG_PATH`, `SIGNATURE_KEY` (base64, ≥32 bytes). If `SIGNATURE_KEY` is missing, generate once at `$DATA_DIR/signature.key` mode 0600 and reuse across restarts (**do not** mint a new key per process). If that file cannot be written: WARN `signature_key_missing`; **do not mint HMAC signatures**; **do not** look up SigStore by session id; thinking summaries may still stream unsigned; turn N+1 has no encrypted-reasoning continuity. `DEBUG_CAPTURE_BODIES` (must be `on` **and** CLI `debug on` window for body capture — YAML `debug_capture_bodies` is display-only / ignored as an on-switch). `ADMIN_KEY` (only if optional admin HTTP is built). There is **no** global `CODEX_HOME` override that both subscriptions share. Import uses `--import-default-codex-home` on a single `login`.

**Rejected config keys (do not port):** `subscription_aliases`, `teams` on aliases, `gemini` in surfaces, `compression_*`, `copilot_*`, `pricing_sync_*`, `watchdog*`, `alerting`, `alert_*`, `health_snapshots`, `latency_breaker`, `public.*`, `STORE_BACKEND=postgres`. (`affinity_idle_ttl` **is** in v1; do not port a global `affinity_enabled` off-switch that would disable stickiness on overflow aliases.)

Default inference bases on serve:

- Anthropic (overflow / global aliases): `http://127.0.0.1:$PORT/anthropic`
- Anthropic Pro pin: `http://127.0.0.1:$PORT/s/pro/anthropic`
- Anthropic Enterprise pin: `http://127.0.0.1:$PORT/s/enterprise/anthropic`
- OpenAI (when enabled): `http://127.0.0.1:$PORT/openai/v1` (+ the same `/s/{sub}` prefix)

---

## 8. Claude Code contract

Documented recipes (must ship in the new repo README):

**Work (Enterprise only):**

```bash
export ANTHROPIC_BASE_URL=http://127.0.0.1:10001/s/enterprise/anthropic
export ANTHROPIC_API_KEY=cdx_…
# picker: gpt-ent
```

**Personal (Pro only):**

```bash
export ANTHROPIC_BASE_URL=http://127.0.0.1:10001/s/pro/anthropic
export ANTHROPIC_API_KEY=cdx_…
# picker: gpt-pro
```

**Overflow (bare prefix, alias `gpt`):**

```bash
export ANTHROPIC_BASE_URL=http://127.0.0.1:10001/anthropic
export ANTHROPIC_API_KEY=cdx_…
# picker: gpt   # Pro first, Enterprise if Pro's circuit is open
```

If `alias[1m]` is advertised and then withdrawn, delete `~/.claude/cache/gateway-models.json` and restart Claude Code.

**Headers to honor:**
- `x-api-key` / `Authorization`
- `x-claude-code-session-id` → `request_log.session_id` **and** overflow affinity key
- `anthropic-version`

**Behavior copied from llm-gateway / Codex CLI because Claude Code depends on it:**
- Strip `context_management`, `diagnostics`, `diagnostic` (compaction is client-side via usage, not server-side context_management)
- Effort mapping including adaptive → medium (table in §6.6)
- Thinking summaries only; `thinking.signature` is HMAC hex; encrypted blob is SigStore-only (never in the Anthropic payload)
- `prompt_cache_key` from session id; disjoint cache tokens so the context meter and compaction work
- Local `count_tokens` + 1M scale parity
- 499 on client abort
- Context-window errors as `invalid_request_error` with the known overflow phrase passed through
- Thinking continuity **must not** cross Pro ↔ Enterprise
- Images forwarded when present

---

## 9. Data flow (happy path)

1. Claude Code POST `/s/enterprise/anthropic/v1/messages` (or bare `/anthropic` with alias `gpt-ent`) with stream true, tools, thinking.
2. Key middleware loads key attributes; optional `pin_subscription` intersects with path pin.
3. Anthropic surface parses body, strips unsupported fields, builds `Inbound`.
4. Router resolves alias → filtered targets (Enterprise only on this path) → `enterprise:gpt-5.5` if circuit closed.
5. Translate IR → Responses JSON; attach **Enterprise** OAuth bearer and account headers.
6. Transport streams SSE; first byte sets `ttft_ms`.
7. Events rendered as Anthropic SSE; usage normalized; signatures minted **bound to `enterprise`**.
8. On completion: `usage_records.subscription=enterprise` + `request_log` written asynchronously.
9. Overflow path only: if 429, strike **that** breaker, Retry-After; pick next healthy target in the alias; drop old thinking handle; retry once per remaining closed target then exhaust.

**Error mapping**

| Condition | Client sees |
|---|---|
| Bad/missing key | Anthropic 401 |
| Unknown alias | Anthropic 404 |
| HMAC verify fail / continuity miss | Drop thinking; continue turn; log `thinking_continuity_miss`; origin `gateway`; no breaker; meter if forwarded |
| `/s/{sub}` empty target set | Anthropic 404; origin `gateway`; no breaker; not metered |
| Image 400 (capability) | Anthropic 400 `invalid_request_error`; origin `provider`; no breaker; meter if usage present |
| Auth dead after refresh (pin) | Anthropic 401 `authentication_error`; origin `provider`; no strike; not metered |
| Auth dead (overflow) | Skip that sub; pick sibling or exhaust 503; origin `provider` |
| Body too large / JSON | Anthropic 400 `invalid_request_error` |
| Upstream context overflow (known phrase) | Anthropic 400, provider message verbatim |
| Other upstream 4xx | Anthropic 400, sanitized `type/code`; origin `provider`; **no** strike; **no** overflow retry |
| Upstream 5xx / network | Anthropic 502 `api_error` after retries |
| All circuits open | 429 or 503 as in §6.7 |
| Client disconnect | HTTP **499** `client_canceled` if writable; always log; **no** breaker strike |

Origin classification (should-have): `client` (abort, 4xx parse), `gateway` (key, route, budget), `provider` (upstream).

---

## 10. Auth onboarding

```
codex-proxy login --subscription pro
codex-proxy login --subscription enterprise
```

1. Confirm the name exists in config (`pro` or `enterprise`). Missing `--subscription` → usage error. Print the resolved `CODEX_HOME` path before opening a browser.
2. Set `CODEX_HOME=$DATA_DIR/subscriptions/<name>`. Prefer SDK **device-code** for the **second** subscription (avoids reusing the first browser session). First subscription may use browser login. If a given SDK release lacks device-code, spawn `codex login` in that home so the sibling account's files are untouched. Enterprise may be SSO/workspace; Pro may be personal ChatGPT — both must succeed independently.
3. On success write `auth.json` 0600, set `subscription_state.onboarded=1`, bump `auth_generation`, store `account().plan` and `chatgpt-account-id`, **set health status `ok`**. If `account().plan` disagrees with YAML `plan:` **WARN and continue** unless `--strict-plan` (should-have). Print plan + masked account id. Never print access/refresh tokens.

`reauth --subscription <name>` is the same flow for that name only.

Import: `login --subscription pro --import-default-codex-home` copies `~/.codex/auth.json` into the Pro tree. A second import of the same file bytes into `enterprise` is rejected (one ChatGPT identity cannot back both subscriptions).

---

## 11. Observability

Must: structured logs with `request_id`, **`subscription`**, `alias`, `actual_model`, `status`; `request_log` rows; usage rows; CLI summary that prints Pro and Enterprise side by side.

Should: `debug on` window auto-off after `debug_max_window`; body capture **double-gated** (`debug on` **and** `DEBUG_CAPTURE_BODIES=on`); captured bodies **strip** `Authorization`, `x-api-key`, `encrypted_content`, `thinking.signature`, refresh tokens; CLI query of last N logs; SSE tail on a loopback admin route guarded by `ADMIN_KEY`.

Discarded: replay, Slack, Grafana.

Retention: usage 18 months default, logs 30 days, both overridable.

---

## 12. Testing strategy

TDD at module boundaries. No live ChatGPT calls in CI.

- **Auth:** fake SDK; two `CODEX_HOME`s; 0600 files; import-once; Pro refresh does not block Enterprise; 401 retry once **per** subscription.
- **Transport:** recorded Responses SSE fixtures → canonical events; header-leak test (Pro token never on Enterprise POST).
- **Translate:** golden Anthropic pairs (tool_use, thinking, cache split, abort, image); signature minted for `pro` rejected on `enterprise`; second-turn **same effort** identical prefix asserts `prompt_cache_key` stable and usage mapper emits cache_read; second-turn **changed effort** asserts prefix SHA change (expected miss); HMAC wrapper absent from outbound prefix SHA; SigStore round-trip (`store:false` + `encrypted_content` in `input`, Anthropic signature is HMAC-only); prefix SHA does not change when only headers/diagnostics change.
- **Codex-shape:** outbound JSON includes `store:false`, `include` encrypted reasoning, `parallel_tool_calls`, no Anthropic-only keys. Fixture schema owned by `transport.ts` (har-like JSON: request headers+body, SSE frames).
- **Router:** `/s/enterprise` never calls Pro; overflow standby engages when Pro circuit is open **or** Pro `needs-reauth`; no strike on 499 or 401-after-refresh; exhaustion emits no extra POST; affinity repin drops continuity (`dropContinuity`).
- **Surface:** Claude Code bodies with `diagnostics` stripped; `/s/pro` models list hides `gpt-ent` if that alias has no Pro targets; `count_tokens` vs recorded usage ±5% (or fallback path); 499 envelope; `[1m]` strip before route; 1M scale on completed usage; overflow-phrase → `invalid_request_error`.
- **Ready:** `/ready` 200 when one sub is `ok` and the sibling is `needs-reauth`; 503 when both pending.
- **Meter:** stream usage landed with `subscription=enterprise`; pre-forward 401 not metered; 499 not metered; summary splits accounts **and models** + cache-hit ratio.
- **Security:** body-capture redaction test; `request_log` row has no bearer/blob columns; header-leak Pro vs Enterprise.
- **Two traces:** Pro and Enterprise recorded Responses POSTs frozen under `fixtures/codex/{pro,enterprise}/`.

A **manual** owner gate (not CI): one real Claude Code turn on **each** pin (`/s/pro` and `/s/enterprise`), plus one overflow failover (force Pro breaker in debug).

---

## 13. Runtime and deploy

- Node.js 22+, TypeScript strict, ESM.
- Package manager: pnpm.
- HTTP framework: pick one (Fastify or Hono) and stay; no Express unless already standard for the implementer — **Hono** is the default (small, fetch-native, easy SSE).
- SQLite via `better-sqlite3` or `libsql` — pick one; default **libsql** (pure-ish / easier deploy). If native bindings block the owner's machine, switch to `better-sqlite3`.
- Docker Compose should-have: single `codex-proxy` service, volume for `$DATA_DIR`, published port 10001.
- Caddy TLS should-have, not blocking v1 local.

---

## 14. Mapping from llm-gateway (what to reuse as behavior, not code)

Reuse as **spec behavior:** Anthropic surface semantics, IR event model, effort/thinking/tool-name/cache math, alias + per-target breaker, `/s/{sub}` pin, API keys, request_log fields, auth-health enum, file config completeness rule, even-pick + weight-0 standby.

Do **not** port: Go packages, Copilot rawclient/editor headers, Gemini, compressor, claude-mem, frontend, magic-link, LiteLLM sync, nano-AIU, `/t/{team}`, `subscription_aliases`, latency breaker, control-plane mux.

---

## 15. Suggested implementation parallelization (after spec approval)

Do not start these until the owner accepts this spec. Then a writing-plans session should produce per-module plans. Natural slices:

1. **Foundation** — config load (two subscriptions), store migrations, CLI skeleton, health routes (serial)
2. **Keys** — parallel with 3 after 1
3. **Codex auth + transport + catalog** — **two** homes, header isolation tests; parallel with 2 after 1
4. **Canonical + translate Anthropic↔Responses** — Codex-shaped body, `prompt_cache_key`, encrypted reasoning, cache math, 1M scale; parallel with 3 once fixture format is agreed
5. **Surface + router + breaker + `/s/{sub}` + overflow affinity** — after 3+4
6. **Meter + request_log + per-sub ratelimit** — after 5
7. **Claude Code Connect README (two profiles) + Docker** — after 5
8. **Should-have** — weighted SWRR, OpenAI surface, remaining-quota portal, key pin, debug — after 6

Constraint from llm-gateway operations: **do not merge concurrent agents onto a shared branch**; one integration line, sequential merges.

---

## 16. Spec self-review (pass 2)

- **Placeholders remaining:** only the Phase 0 spike list in §18 (each names the decision it freezes). No TBD in must-have behavior.
- **Pass 3 closures:** `/ready` after login and serve-start probe; catalog membership in resolve filters; `stop_reason` + `input_json_delta`; local RPM vs overflow. **A1–A13 pass 3: CLEAN.**
- **Pass 5 (source-feasibility fold-in, not a live freeze):** HTTP-only v1 / WS = GO=no; `session-id`/`thread-id` on the wire; P0.3 may drop `{subscription}:` from the body key; file `auth.json` + child-process login; `[1m]` gated on live max ≥ 1M. Live traces still belong to Phase 0.
- **Consistency:** product shape A; `pro`/`enterprise`; `/s/{sub}`; `cdx_`; no `codex exec` on inference. Classification sigstore is must-have (matches design). Bare `/openai` is should-have with the OpenAI surface. count_tokens is required. 499 is the abort envelope.
- **Cache vs effort:** success criterion 6 no longer claims a hit after an effort change.
- **HMAC vs Anthropic size:** signature is HMAC of `{subscription, blob_hash}`; blob lives in SigStore; never stuffed into `thinking.signature`.
- **HMAC vs cache:** signature bytes never enter the model-visible prefix; persistent key at `$DATA_DIR/signature.key`.
- **Auth dead:** pin 401; overflow skips that sub; no strike.
- **ToS:** named as an owner go/no-go, not ignored (§18).
- **Scope:** should-have items labeled in the example config; discarded llm-gateway keys still absent.

---

## 17. Owner review gate

Do **not** start implementation until this spec **and** the phase plans are approved.

Owner decisions that cannot be closed in the spec (checklist):

1. **ToS / unofficial API** — local personal+work use of `chatgpt.com/backend-api/codex` as `ANTHROPIC_BASE_URL` is accepted (not a redistributable ChatGPT API product).
2. **Shared `cdx_` key** vs requiring `pin_subscription` / path-pin-only (should-have key pin). Default: one key may call both pins; path chooses the account.
3. **Overflow primary** — example uses Pro `weight: 1`, Enterprise `weight: 0`. Confirm.
4. **Phase 0 spike** must pass (or you sign the no-go) before Phase 1 merge to main.

Reply with changes, or approve spec + plans together.

---

## 18. Risks, spikes, fallbacks (A4 / A11)

**Legal (owner).** This product wraps ChatGPT subscription OAuth as an Anthropic-compatible HTTP API for a **non-OpenAI client**. That is unofficial. There is **no** `api.openai.com` + API-key fallback (that would leave ChatGPT billing). If the owner cannot accept the risk, stop at Phase 0.

**Phase 0 spike (go/no-go) — freeze, then Phase 1.** Capture **two** live Codex CLI traces (Pro and Enterprise). Decisions frozen:

| # | Decision frozen | Fallback if fail |
|---|---|---|
| P0.1 | Exact Responses **HTTP** URL + load-bearing header **names** from two traces (`originator`, UA, `version`, `chatgpt-account-id`, `session-id`, `thread-id`; `OpenAI-Beta` only if HTTP traces have it) | **Stop** if HTTP 401/403/404, or if only WebSocket works (v1 has no WS client). Do not invent headers. Do not copy `OpenAI-Beta` onto HTTP unless both traces include it. No `api.openai.com`. |
| P0.2 | `store:false` + `include: ["reasoning.encrypted_content"]` accepted; blob size | If 400, fixture-lock the working `include`/`store` pair. If blob too large for process memory, cap SigStore entries (LRU) and drop oldest continuity. If `previous_response_id` is required, **only** enable with `store:true` **and** owner sign-off (ids leave the host). Default remains store:false. |
| P0.3 | `prompt_cache_key` honored on subscription auth (cached_tokens > 0 on identical prefix) | Still send a key. If prefixed `{subscription}:…` misses: retry spike with body key **equal to** `session-id`/`thread-id` (unprefixed Claude session UUID). If still 0: success criterion 6 becomes “fields present, hit best-effort”; README warns. **Do not** add a compressor. |
| P0.4 | `prompt_cache_options.ttl` accepted or 400 | Omit (should-have). Codex CLI `ResponsesApiRequest` currently has no this field — omit unless the fixture has it. |
| P0.5 | Tokenizer id vs one usage fixture ±5% | Fallback: session last provider total for `count_tokens`. |
| P0.6 | Image parts on this backend | Keep forward; 400 → Anthropic 400, no text-only retry. |
| P0.7 | 429 body / Retry-After / Codex rate-limit headers | Parse in order: `Retry-After` → `x-codex-*-reset-at` → 5s default open. Also treat usage-limit **SSE** as 429 for overflow. |
| P0.8 | Pro vs Enterprise header/catalog diffs; live max context | Two fixture trees; never share header bags. Aliases use ids present in **that** catalog. `[1m]` only if live `MaxContextTokens >= 1_000_000`. |
| P0.9 | Sampling fields (`temperature`, …) 400 | Omit on GPT-5.x (already required). |
| P0.10 | SDK `login` / device-code vs `codex login` spawn; file vs keyring | Document the winner per SDK version; both code paths remain. Force **file** `auth.json` for proxy homes. Spawn login/reauth with isolated `CODEX_HOME`. Refuse keyring-only import and duplicate `chatgpt_account_id`. |
| P0.11 | `reasoning.summary: "auto"` accepted | Omit `summary` if 400; keep `effort`. Catalog default may be `"none"` — fixture-lock. |
| P0.12 | Catalog keep-alive HTTP URL (if any) | If **not captured**, Phase 3 keep-alive is **per-sub token refresh only** (still two clients; still a header-leak test on whatever HTTP it sends). Do not invent a models path. |

**Known infeasibilities (do not attempt):**

- Using `@openai/codex-sdk` `thread.run()` as the Messages backend.
- Official OpenAI API as a ChatGPT-subscription substitute.
- Stuffing encrypted CoT into Anthropic `thinking.signature`.
- Sharing one `CODEX_HOME` / `auth.json` across Pro and Enterprise.
- Server-side `context_management` / OpenAI compact as Claude Code compaction.

**Likely-false assumptions to re-check in P0:** ChatGPT subscription may **not** honor body `prompt_cache_key` the same way `api.openai.com` does (CLI comment: affinity is the `session-id` header); `{subscription}:` prefix may bust hits; `OpenAI-Beta` may be WS-only; HTTP `/responses` may be fallback behind WebSockets (WS-only = GO=no); shipped context windows may be 272k–872k (no `[1m]`); Enterprise workspace SSO may omit `chatgpt-account-id`; encrypted_content may be absent on some model slugs; Pro and Enterprise model ids may differ; Auto/keyring may delete `auth.json`; `reasoning.summary: "auto"` may 400 (catalog default `"none"`).

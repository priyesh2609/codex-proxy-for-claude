# Codex Proxy Phase 7 — Connect recipes and deferred belt

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** An operator can point Claude Code at the proxy using two profiles (Pro pin, Enterprise pin) plus optional overflow, without reading the spec.

**Architecture:** README-only for must-have. Docker Compose is should-have and ships **if** it stays a single service. No OpenAI surface, no SWRR, no key-pin enforcement, no quota portal, no body capture in this phase.

**Tech Stack:** Docs + optional `docker-compose.yml`.

**Spec:** §8, §11, §13, classification should-have belt.

## Global Constraints

- Do **not** implement deferred should-haves here. List them as a backlog table so a later agent does not “helpfully” add them into v1.
- Manual live gate is **owner**, not CI.

---

## File Structure

- Create: `README.md` (new repo)
- Create: `docker-compose.yml` (should-have)
- Create: `docs/DEFERRED.md`
- Modify: none of the inference pipeline

---

### Task 1: README Connect recipes

**Files:**
- Create: `README.md`

**Interfaces:**
- Produces: copy-paste env for three profiles matching spec §8.

- [ ] **Step 1: Write README sections**

```markdown
# Codex SDK Proxy

Protocol proxy: Claude Code Anthropic HTTP → ChatGPT Codex Responses.
Not an agent. Never runs `codex exec` on inference.

## Login (both accounts)

codex-proxy login --subscription pro
codex-proxy login --subscription enterprise
codex-proxy keys issue --user … --device … --application claude-code

## Work (Enterprise only)

export ANTHROPIC_BASE_URL=http://127.0.0.1:10001/s/enterprise/anthropic
export ANTHROPIC_API_KEY=cdx_…
# picker: gpt-ent

## Personal (Pro only)

export ANTHROPIC_BASE_URL=http://127.0.0.1:10001/s/pro/anthropic
export ANTHROPIC_API_KEY=cdx_…
# picker: gpt-pro

## Overflow (optional)

export ANTHROPIC_BASE_URL=http://127.0.0.1:10001/anthropic
export ANTHROPIC_API_KEY=cdx_…
# picker: gpt   # Pro first; Enterprise if Pro's circuit is open or needs-reauth

## Prompt cache

Hits require the same session, same effort, and byte-identical prefix.
Changing Claude Code effort is an expected miss. Diagnostics headers do not bust cache.

If alias[1m] disappears from the picker: delete ~/.claude/cache/gateway-models.json and restart Claude Code.
```

Also document: unofficial ChatGPT backend; local use; `/health` vs `/ready`.

- [ ] **Step 2: Commit** `docs: Claude Code connect recipes for Pro and Enterprise`

---

### Task 2: Docker (should-have) + deferred list

**Files:**
- Create: `docker-compose.yml`
- Create: `docs/DEFERRED.md`

**Interfaces:**
- Single service `codex-proxy`, volume `./data:/data`, port 10001, env `DATA_DIR=/data`.

- [ ] **Step 1: Compose file** with no extra sidecars (no Grafana, no Caddy required).

- [ ] **Step 2: `docs/DEFERRED.md`**

| Item | Class | Notes |
|---|---|---|
| Weighted SWRR | should-have | Even-pick is v1 |
| Per-key `pin_subscription` enforcement | should-have | Column already exists |
| OpenAI `/openai` surface | should-have | |
| Remaining-quota portal | should-have | |
| `prompt_cache_options.ttl` | should-have | Fixture-locked omit |
| Denylist non-empty | should-have | |
| Debug body capture | should-have | Double-gate + redaction when built |
| Live SSE tail | should-have | |
| `--strict-plan` login | should-have | |

- [ ] **Step 3: Commit** `docs: defer should-have belt and add compose`

---

### Task 3: Owner live gate (manual, not CI)

**Files:** none

- [ ] One Claude Code turn on `/s/pro/anthropic`
- [ ] One turn on `/s/enterprise/anthropic`
- [ ] Force Pro overflow with a procedure that matches Phase 6: set `subscriptions.pro.rpm_limit: 1` (not `0` — `0` is unlimited) and send a second overflow-alias turn in the same RPM window; **or** drive Pro to `needs-reauth` (do **not** `logout` — `pending` is not ineligible). Confirm the overflow alias POSTs Enterprise and omits `encrypted_content`. Debug CLI is deferred — do not rely on it.
- [ ] Abort in-flight turn → 499, circuits still closed
- [ ] `codex-proxy usage summary` shows both subscriptions

**Phase 7 / v1 done when:** README recipes work on the owner machine and deferred items are written down, not implemented.

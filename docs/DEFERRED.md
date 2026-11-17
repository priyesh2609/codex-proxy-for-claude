# Deferred and excluded work

This file is a scope guard for v1. The items below are not implied by accepted
configuration fields, database columns, or older upstream plans. Do not add
them during a bug fix or operator-doc update without a separately approved
design and security review.

## Deferred backlog

| Item | Current v1 behavior | Required before implementation |
|---|---|---|
| Docker / Compose | No image or compose file. Run the local Go binary directly. | Threat model mounts, UID/file modes, loopback publishing, image provenance, and backup semantics. |
| Deployment infrastructure | No Kubernetes, VM service, launch daemon, public ingress, or hosted service. | Explicit environment, ownership, network boundary, secrets, monitoring, and rollback design. |
| TLS / Caddy | Loopback HTTP only. | Local certificate lifecycle and proof that the listener cannot become remotely reachable. |
| OpenAI surface | No `/openai` routes, chat completions, Responses, or embeddings surface. | Separate public contract and translation/authorization tests. |
| Weighted SWRR | Positive-weight targets are even-picked; `weight: 0` is standby. | Scheduling semantics, affinity interaction, and deterministic tests. |
| Per-key `pin_subscription` enforcement | The optional value is stored as metadata only. Hard isolation uses `/s/pro` or `/s/enterprise`. | Conflict behavior (403), migration, route tests, and operator rollout. |
| Per-key limits, expiry, and IP allowlists | All active keys use global/per-subscription controls. | Policy schema, clock/network trust model, and revocation tests. |
| Remaining-quota portal | Health and usage summaries do not claim remaining subscription quota. | A reliable upstream quota contract and UI/API disclosure review. |
| Token quota / budget enforcement | `settings.budget.*` parses; `amount: 0` is off and nonzero values are not enforced. | Precise token window, warning/block semantics, overflow behavior, and accounting tests. |
| `prompt_cache_options.ttl` | Omitted from upstream requests, as frozen in Phase 0. | Live provider proof and cache-key regression tests. |
| Catalog union cache | `settings.catalog_union_ttl` is reserved and unused. Catalogs remain subscription-local. | Isolation-safe union semantics and stale-catalog recovery. |
| Reviewed non-empty denylist policy | Router enforcement already supports exact matching on either a bare model ID (`gpt-5.5`) or full target ID (`pro:gpt-5.5`); the checked-in operator policy is `denylist: []`. | Select reviewed entries and validate the resulting alias/model lists before shipping a non-empty policy. |
| Debug CLI | No `debug on`, `debug off`, or `debug status`. | Time-bounded state, authorization, redaction, and safe defaults. |
| Debug body capture | No request/response body capture. YAML and env names do not enable it. | Double gate, byte cap, comprehensive token/account/reasoning redaction, retention, and tests. |
| Request-log query / live SSE tail | No live-tail/admin stream. | Loopback admin authentication, backpressure, redaction, and bounded retention. |
| `ADMIN_KEY` | Unused because the optional admin HTTP surface is absent. | Independent secret lifecycle and route authorization. |
| Proxy OAuth login / device code | Import-only. The operator authenticates Codex outside the proxy and imports a read-only credential JSON file. | Browser/device-code UX, strict subscription isolation, and secret-file safety review. |
| Proxy `reauth` / `logout` | Reauthentication is external followed by re-import; no proxy command deletes credential rows or source files. | Atomic replacement/deletion semantics, rollback, and sibling-isolation tests. |
| `--strict-plan` | Plan labels are observational hints. Enterprise may report upstream `business`. | Exact accepted-plan mapping and recovery UX. |
| Credential/signature master-key rotation command | No in-place key rotation CLI. | Transactional re-encryption, crash recovery, backup compatibility, and compromise procedure. |
| Anthropic account selection, budgets, or failover | Claude Code owns the Claude login; the proxy forwards the active OAuth credential per request and never stores, identifies, budgets, or fails over Claude accounts. | A reviewed account-identity and credential-storage design. |
| Codex aliases in the `/model` picker on subscription login | Claude Code `2.1.282` skips gateway discovery without an API key or auth token (amendment A1). Codex aliases are typed exactly with `/model <alias>`; the merged discovery endpoint still serves any client that calls it. | A later pinned Claude Code build that runs discovery with subscription OAuth, proven by a new Phase 0 capture. |
| Persistent handoff state | Handoff summaries are memory-only and bounded; a restart forgets them and later boundaries fail open. | Encrypted persistence, retention, and privacy review. |
| Non-Darwin offline maintenance preflight | `scripts/claude-settings-preimage.sh` and the legacy open-handle check in `codex-proxy data backup` require Darwin (`KERN_PROC_ALL`, `/usr/sbin/lsof`); elsewhere they return `preflight_unavailable`. | A verified process/open-handle inspector for the target platform. |
| Online (hot) data backup | `codex-proxy data backup` requires a stopped data directory and the exclusive lock. | SQLite online-backup semantics, key consistency, and lock interaction. |
| Schema downgrade | Schema 12 is forward-only; rollback restores a pre-upgrade whole-directory backup. | A reviewed reverse migration with data-loss analysis. |
| Enterprise inference acceptance | All three Enterprise ledgers are consumed; zero Enterprise-bearing inference is authorized. | New explicit owner approval and a new immutable gate. Existing ledgers are never reset or reused. |
| Secure erase of settings/credential residue | Maintenance removes transaction artifacts and zeroes buffers but claims no media-level secure erase. | A platform storage threat model. |
| Prompt-cache or SigStore persistence | Cache affinity and encrypted-reasoning continuity are bounded in memory. | Encrypted persistence design, isolation keys, expiry, and replay analysis. |

## Explicitly excluded from v1

- Public or multi-user hosting.
- Unattended global Claude or Codex settings rewrites by the daemon or operator
  service utility. The manual offline procedure remains in `docs/OPERATIONS.md`.
  The separately approved fresh Mac installer offers a confirmed, backed-up
  offline Claude settings merge; it does not edit Codex's normal login home.
- `ANTHROPIC_API_KEY` or `ANTHROPIC_AUTH_TOKEN` as a way to reach the gateway;
  both must remain unset because either overrides the Claude subscription
  login.
- Sharing one `CODEX_HOME`, auth file, access token, account header bag, catalog,
  refresh lock, SigStore entry, or circuit state across subscriptions.
- API-key fallback for ChatGPT, `codex exec`, Codex task creation, WebSocket
  inference, or agent-tool execution by the proxy.
- Prompt/request replay, raw-body logging, bearer/client-key logging, encrypted
  reasoning logging, and account-ID logging.
- Grafana, Slack alerts, a React console, team path scopes, Gemini, and a
  Postgres store.
- Guaranteed prompt-cache hits. The wire contract is stable, but ChatGPT may
  report zero cached tokens.
- Inventing or manually forcing unadvertised `[1m]` aliases. Generated
  `-extended[1m]` variants are catalog-dependent and can be advertised when the
  upstream supports an extended window. The old capture's absence of such
  aliases is historical, not a current blanket restriction. The suffix is a
  client hint, not a guarantee of a 1M backend window.

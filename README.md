# Codex Proxy for Claude

`codex-proxy` is a local protocol proxy that translates the Anthropic HTTP
surface used by Claude Code into direct ChatGPT Codex Responses HTTP/SSE calls.
It supports an isolated personal Pro subscription, an isolated Enterprise
subscription, and an optional Pro-first overflow alias.

> **Risk boundary:** this project uses an unofficial ChatGPT backend contract
> frozen from live captures. It is not the OpenAI API, not an agent, and never
> runs `codex exec` or starts a Codex task on the inference path. The listener is
> fixed to `127.0.0.1`; do not expose it through a public bind, tunnel, reverse
> proxy, or container port. Outbound requests still leave the machine for
> ChatGPT. Review your subscription terms and organization policy before use.

## Terms

- **Pin:** a `/s/pro` or `/s/enterprise` URL that can use only that
  subscription.
- **Overflow:** the bare `/anthropic` URL with alias `gpt`; Pro is primary and
  Enterprise is standby.
- **SSE:** Server-Sent Events, the streaming framing used on the Responses
  transport.
- **HMAC / SigStore:** the keyed signature and bounded in-memory store used to
  carry reasoning continuity without returning encrypted provider bytes to the
  client.
- **Data-plane key:** a local `cdx_` credential presented by Claude Code to this
  proxy. It is separate from either ChatGPT credential.

## Architecture and isolation

```text
Claude Code / Agent SDK
          |
          | Anthropic HTTP + cdx_ key
          v
127.0.0.1:10001
  key authentication -> Anthropic parser -> alias/pin router -> translation
                                                  |              |
                                      Pro-only HTTP client   Enterprise-only HTTP client
                                                  |              |
                                                  +---- ChatGPT Codex Responses ----+

Local state: codex-proxy.db + credentials.key + signature.key
```

The proxy maintains separate credential rows, OAuth refresh locks, account
headers, catalogs, HTTP clients, circuit breakers, meters, and continuity state
for `pro` and `enterprise`. Enterprise upstream metadata may call the plan
`business`; the proxy topology name remains `enterprise`. A pin never crosses
subscriptions. Overflow can move to Enterprise when Pro is unavailable, but it
drops Pro reasoning continuity before doing so.

Source `auth.json` files are read-only import inputs. They are never copied,
modified, deleted, logged, or committed. Imported tokens are encrypted in a
custom SQLite store. There is no shared `CODEX_HOME` and no proxy-managed
login, reauthentication, or logout flow.

The client-facing v1 routes are:

| Route | Purpose |
|---|---|
| `POST /anthropic/v1/messages` | Bare alias routing; streaming and buffered responses. |
| `POST /anthropic/v1/messages/count_tokens` | Session-aware local token estimate. |
| `GET /anthropic/v1/models` | Bare aliases visible through the current catalogs. |
| `GET /anthropic/v1/models/{id}` | One bare alias. |
| `POST /s/{subscription}/anthropic/v1/messages` | The messages route, with `{subscription}` exactly `pro` or `enterprise`. |
| `POST /s/{subscription}/anthropic/v1/messages/count_tokens` | The token-count route, hard-filtered to the named subscription. |
| `GET /s/{subscription}/anthropic/v1/models` | Aliases with a live target on the named subscription. |
| `GET /s/{subscription}/anthropic/v1/models/{id}` | One alias after the named-subscription filter. |
| `GET /health` | Process liveness; unauthenticated. |
| `GET /ready` | Provider readiness; unauthenticated. |
| `GET /providers/auth` | Per-subscription auth/plan and breaker snapshot; unauthenticated. |

The checked-in aliases are `gpt-pro`, `gpt-ent`, and `gpt`. Clients cannot send
a raw `subscription:model` target. The commands `codex-proxy subscriptions
health` and `codex-proxy usage summary`, and the Anthropic routes above, are the
approved final v1 contract. An intermediate phase checkout may not expose all
of them until the integration branch is assembled; do not substitute invented
flags or route names.

## Prerequisites, build, and test

- macOS or another local host capable of running the Go binary.
- [mise](https://mise.jdx.dev/) with the checked-in `.mise.toml`; it pins Go
  `1.25.14`.
- Two distinct, already-authenticated Codex source files: Pro at
  `/Users/ppatel/.codex/auth.json` and Enterprise at
  `/Users/ppatel/.codex/auth.accel.json`. The proxy does not create them.
- A private local directory for runtime data and a reviewed `config.yaml`.

From the repository root:

```bash
mise install
make verify
make build
./bin/codex-proxy version
```

`make verify` runs formatting, vet, and unit tests. `make test-race` is the
additional race suite. `make clean` removes `bin/codex-proxy` and clears Go's
test cache; it does not remove configuration or `$DATA_DIR`.

## Configuration

The example [`config.yaml`](config.yaml) contains every accepted YAML key.
Configuration is loaded once at startup and unknown keys fail validation. A
graph change to subscriptions, aliases, targets, surfaces, the denylist, or the
namespace separator requires a restart.

The only numeric zero values with an approved special meaning are called out
below. For circuit and retention settings, zero is not a documented off switch;
keep the positive defaults unless a later release documents otherwise.

| Key | Meaning | Empty or zero semantics |
|---|---|---|
| `model_namespace_separator` | Splits `subscription:model` targets. | Must be exactly `:`; empty is rejected. |
| `subscriptions` | Configured provider topologies. | `[]` leaves no usable provider and `/ready` stays 503. Owner operation declares both names. |
| `subscriptions[].name` | Topology identity. | Exactly one each of `pro` and/or `enterprise`; empty, unknown, and duplicates are rejected. |
| `subscriptions[].type` | Provider kind. | Must be `chatgpt_codex`; empty is rejected. |
| `subscriptions[].plan` | Optional catalog hint. | Omit or use `auto` for no hint. `enterprise` is valid even when upstream reports `business`. It is not an auth gate. |
| `subscriptions[].models` | `auto` or a model-ID list intersected with that subscription's live catalog. | `[]` makes that subscription have no eligible model targets. |
| `subscriptions[].concurrency_limit` | Per-subscription in-flight request cap. | `0` means unlimited; negative is rejected. |
| `subscriptions[].rpm_limit` | Per-subscription request-per-minute cap. | `0` means unlimited; negative is rejected. |
| `aliases` | Client-visible alias map. | `{}` exposes no inference aliases. |
| `aliases.<name>.display_name` | Optional model-list label. | Omitted/empty uses the alias identity. |
| `aliases.<name>.targets` | Ordered target set. Bare strings normalize to weight 1. | An empty target set cannot route and yields not found. |
| `aliases.<name>.targets[].target` | Exact `pro:<model-id>` or `enterprise:<model-id>`. | Empty/malformed targets are rejected. |
| `aliases.<name>.targets[].weight` | Primary/standby classification. Positive targets are even-picked in v1. | `0` is standby and is used only when every positive target is unavailable. Negative is rejected. Values are not proportional weights; weighted SWRR is deferred. |
| `aliases.<name>.surfaces` | Surface allowlist. | Only `anthropic` is accepted. Use `[anthropic]`; do not use omission as a disable switch. |
| `denylist` | Model IDs filtered after catalog membership. | Keep `[]` in v1; non-empty enforcement is deferred. |
| `settings.keepalive_interval` | Periodic independent subscription probes. | `0`, `0s`, or a negative duration disables only periodic keepalive; startup probes still run. |
| `settings.models_refresh` | Periodic per-subscription catalog refresh. | `0`, `0s`, or a negative duration disables the periodic refresh; startup probing remains. |
| `settings.catalog_union_ttl` | Reserved catalog-union lifetime. | Accepted but unused in v1; zero has no runtime effect. |
| `settings.debug_max_window` | Reserved maximum debug window. | Debug mode is deferred; zero has no runtime effect. |
| `settings.debug_capture_bodies` | Display-only reserved field. | `false` is the safe value. `true` does not activate capture. Body capture is deferred. |
| `settings.debug_body_max_bytes` | Reserved body-capture cap. | Deferred; zero has no runtime effect. |
| `settings.max_request_body` | Maximum inbound body bytes. | Must be greater than zero. `MAX_REQUEST_BODY` can override it with another positive integer. |
| `settings.breaker_strike_threshold` | Server-failure strikes before a target circuit opens. | Use a positive value; zero is not an off switch. Provider 429 opens immediately for its retry interval. |
| `settings.circuit_open_ms` | Initial circuit-open interval in milliseconds. | Use a positive value; zero has no approved disable meaning. |
| `settings.circuit_half_open_probes` | Concurrent probes allowed while half-open. | Use a positive value; zero has no approved meaning. |
| `settings.circuit_close_successes` | Successful probes needed to close. | Use a positive value; zero has no approved meaning. |
| `settings.circuit_backoff_factor` | Reopen-duration multiplier. | Use a positive value; zero has no approved meaning. |
| `settings.circuit_max_open_ms` | Maximum circuit-open interval. | Use a positive value; zero has no approved meaning. |
| `settings.circuit_jitter_fraction` | Randomizes reopen timing. | `0` removes jitter; it does not disable the breaker. |
| `settings.affinity_idle_ttl` | Idle lifetime for multi-target session affinity and in-memory continuity state. | Use a positive duration. Zero is not a supported way to disable isolation or affinity. |
| `settings.log_format` | Structured log formatting policy. | Use `auto`; empty has no documented meaning. |
| `settings.usage_retention` | Usage-row retention duration; default `13152h` (about 18 months). | Use a positive duration; zero has no approved keep-forever meaning. |
| `settings.log_retention` | Request-log retention duration; default `720h` (30 days). | Use a positive duration; zero has no approved keep-forever meaning. |
| `settings.rate_limits.global_concurrency` | Cross-subscription in-flight cap. | `0` means unlimited; negative is rejected. |
| `settings.rate_limits.global_rpm` | Cross-subscription requests-per-minute cap. | `0` means unlimited; negative is rejected. |
| `settings.budget.unit` | Reserved token-budget unit. | Keep empty while `amount` is zero. Budget enforcement is deferred. |
| `settings.budget.amount` | Reserved global token budget. | `0` means off. Nonzero budgets are not enforced in v1. |
| `settings.budget.window` | Reserved budget window. | `monthly` is the example; no v1 enforcement. |
| `settings.budget.action` | Reserved exhaustion action. | Must parse as `block` or `warn`; neither is enforced while budgets are deferred. |

Environment-only settings are:

| Variable | Behavior |
|---|---|
| `CONFIG_PATH` | YAML path; defaults to `./config.yaml`. |
| `DATA_DIR` | Private state directory; defaults to `./data`. |
| `PORT` | Loopback port; defaults to `10001`. The bind address remains `127.0.0.1`. |
| `MAX_REQUEST_BODY` | Positive-integer override for `settings.max_request_body`. |
| `SIGNATURE_KEY` | Optional base64 key of at least 32 decoded bytes. If unset, the proxy creates/reuses `$DATA_DIR/signature.key`; if supplied, it installs that value and must match an existing file. Prefer file reuse instead of repeatedly supplying this variable. |

`DEBUG_CAPTURE_BODIES` and `ADMIN_KEY` belong only to deferred debug/admin
features and do nothing in v1.

## Runtime files and fail-closed behavior

| Path under `$DATA_DIR` | Mode | Contents and behavior |
|---|---:|---|
| `.` | `0700` | Must be an ordinary directory, not a symlink. It is created or tightened at open. |
| `codex-proxy.db` | `0600` | SQLite state: encrypted credentials, key hashes, catalogs, status, request logs, and usage. |
| `codex-proxy.db-wal`, `codex-proxy.db-shm` | `0600` when present | SQLite sidecars; non-regular files and symlinks are rejected. |
| `credentials.key` | `0600` | Exactly 32 raw bytes for AES-256-GCM credential encryption. |
| `signature.key` | `0600` | HMAC key for thinking signatures; at least 32 bytes. |

Existing encrypted credential rows with a missing, malformed, wrong, or
wrong-mode `credentials.key` make startup fail. A decryption/AAD mismatch also
fails startup. Never restore the database without its matching credential key.

The signature key has a different failure mode: if it cannot be loaded or
installed, the proxy warns, emits thinking summaries without a signature, does
not mint or resolve HMAC continuity, and continues without encrypted-reasoning
continuity. It never exposes the key or encrypted reasoning bytes.

See [`docs/OPERATIONS.md`](docs/OPERATIONS.md) for backup, restore, rotation,
shutdown, and cleanup rules.

## Import Pro and Enterprise credentials

Create each source auth file by logging into the intended account with Codex
outside this proxy. The owner-approved source paths are exact and must not be
swapped between subscriptions. The proxy reads them but never modifies them.

```bash
DATA_DIR='<absolute-data-dir>' make auth-import \
  SUBSCRIPTION=pro \
  AUTH_FILE='/Users/ppatel/.codex/auth.json'

DATA_DIR='<absolute-data-dir>' make auth-import \
  SUBSCRIPTION=enterprise \
  AUTH_FILE='/Users/ppatel/.codex/auth.accel.json'
```

The equivalent built-binary commands are:

```bash
DATA_DIR='<absolute-data-dir>' ./bin/codex-proxy auth import \
  --subscription pro \
  --auth-file '/Users/ppatel/.codex/auth.json'

DATA_DIR='<absolute-data-dir>' ./bin/codex-proxy auth import \
  --subscription enterprise \
  --auth-file '/Users/ppatel/.codex/auth.accel.json'
```

The importer accepts a regular, non-symlink file up to 1 MiB, validates a
strict ChatGPT credential shape, encrypts it before persistence, and performs
the database update atomically. It rejects the same source bytes or account
identity across subscriptions. Re-importing changed credentials into the same
subscription advances that subscription's generation without touching its
sibling.

Inspect masked local state without making an inference call:

```bash
DATA_DIR='<absolute-data-dir>' ./bin/codex-proxy auth status
```

`auth probe --subscription <pro|enterprise>` performs a live OAuth refresh and
updates encrypted state; reserve it for an intentional operator check. It is
not a login command and it does not read or modify the source auth file.

## Issue and manage a client key

```bash
DATA_DIR='<absolute-data-dir>' ./bin/codex-proxy keys issue \
  --user '<user>' \
  --device '<device>' \
  --application claude-code \
  --label '<label>'
```

The `key=cdx_...` plaintext is shown exactly once. Put it directly into an
approved secret manager; do not paste it into a command, shell-history file,
chat, log, or checked-in settings. The database stores only its SHA-256 hash,
its short prefix, and operator metadata.

```bash
DATA_DIR='<absolute-data-dir>' ./bin/codex-proxy keys list
DATA_DIR='<absolute-data-dir>' ./bin/codex-proxy keys revoke --id '<key-id>'
```

`keys list` cannot recover plaintext. Revocation is immediate. Issue a
replacement, update the client, verify it, and then revoke the old ID.
`--pin-subscription` is accepted as stored metadata, but v1 key-pin enforcement
is deferred; use the pinned URL when a hard account boundary is required.

## Start and observe the proxy

Run from the repository root so the default config path is unambiguous:

```bash
DATA_DIR='<absolute-data-dir>' \
CONFIG_PATH='<absolute-path-to-config.yaml>' \
PORT='10001' \
./bin/codex-proxy serve
```

The server performs an immediate non-inference catalog probe for every imported
subscription, then listens only on `127.0.0.1:10001`. Stop it with `Ctrl-C` or a
targeted `SIGTERM`; shutdown is graceful.

```bash
curl --fail --silent 'http://127.0.0.1:10001/health'
curl --silent --write-out '\nHTTP %{http_code}\n' 'http://127.0.0.1:10001/ready'
curl --fail --silent 'http://127.0.0.1:10001/providers/auth'
PORT='10001' ./bin/codex-proxy subscriptions health
```

- `/health` returns 200 when the process can answer HTTP.
- `/ready` returns 200 when at least one subscription is `ok`; it returns 503
  with provider details when neither is usable.
- `/providers/auth` returns both topology names with `pending`, `ok`,
  `needs-reauth`, or `unknown`, optional plan labels, and the final v1 breaker
  snapshot.
- `subscriptions health` reads the running server's snapshot. It does not
  construct a separate, always-closed breaker view.

## Claude Code recipes

These recipes are command-scoped and make no change to global Claude or Codex
settings. The installed CLI was checked for `--bare`, `-p`/`--print`,
`--output-format stream-json`, `--model`, and `--effort`. `--bare` prevents
OAuth/keychain reads and skips user/project customization; provide any required
context explicitly.

Load the plaintext-once client key into a non-exported shell variable using a
hidden prompt. The key itself is not written into shell history:

```zsh
read -r -s 'CODEX_PROXY_CLIENT_KEY?codex-proxy client key: '
echo
```

### Personal: Pro only

```bash
ANTHROPIC_BASE_URL='http://127.0.0.1:10001/s/pro/anthropic' \
ANTHROPIC_API_KEY="$CODEX_PROXY_CLIENT_KEY" \
claude --bare -p '<prompt>' --output-format stream-json --model 'gpt-pro'
```

### Work: Enterprise only

```bash
ANTHROPIC_BASE_URL='http://127.0.0.1:10001/s/enterprise/anthropic' \
ANTHROPIC_API_KEY="$CODEX_PROXY_CLIENT_KEY" \
claude --bare -p '<prompt>' --output-format stream-json --model 'gpt-ent'
```

### Optional overflow: Pro primary, Enterprise standby

```bash
ANTHROPIC_BASE_URL='http://127.0.0.1:10001/anthropic' \
ANTHROPIC_API_KEY="$CODEX_PROXY_CLIENT_KEY" \
claude --bare -p '<prompt>' --output-format stream-json --model 'gpt'
```

Clear the temporary shell value when finished:

```bash
unset CODEX_PROXY_CLIENT_KEY
```

For a consistent cache prefix, keep the model and effort explicit and stable
across turns. Add, for example, `--effort medium` to every invocation in a
session rather than changing it midway.

### Claude Agent SDK — final-gate verification required

Pass the same base URL and client key only in the Agent SDK process environment,
and set the SDK request's model option explicitly to `gpt-pro`, `gpt-ent`, or
`gpt`. The language/version-specific SDK API is intentionally not guessed here:

```bash
ANTHROPIC_BASE_URL='http://127.0.0.1:10001/s/enterprise/anthropic' \
ANTHROPIC_API_KEY="$CODEX_PROXY_CLIENT_KEY" \
node '<agent-sdk-entrypoint-with-model-gpt-ent>'
```

This boundary must be verified in the final manual acceptance gate against the
exact Agent SDK version in use. Do not write these values to global Claude or
Codex settings as a workaround.

## Cache, effort, thinking, and tools

- `x-claude-code-session-id` is copied **unprefixed** to upstream
  `prompt_cache_key`, `session-id`, and `thread-id`. Subscription isolation is
  enforced outside that wire value.
- A prompt-cache hit is best-effort. It requires the same session, same effort,
  and a byte-identical model-visible prefix. The Phase 0 second turns produced
  zero cached tokens, so stable wire fields—not a guaranteed hit—are the v1
  contract.
- Diagnostics, request IDs, cache-control annotations, and the HMAC wrapper do
  not change the model-visible prefix. Changing effort is an expected miss.
- Explicit `output_config.effort` wins. Adaptive/enabled thinking maps to
  `medium` when no explicit effort is present; disabled thinking maps to none.
- Thinking summaries may be returned to Claude. The client-visible signature
  is HMAC-SHA256 hex only; encrypted reasoning remains in the bounded in-memory
  SigStore and never appears in Anthropic payloads, SQLite, or logs.
- HMAC lookup includes the subscription. A Pro signature cannot recover an
  Enterprise blob. Any overflow repin across subscriptions drops continuity
  and rebuilds the translated request and cache context.
- `tool_use` maps to a Responses function call and `tool_result` maps back to a
  `function_call_output` with the original call ID. Tool results do not cross
  subscription boundaries through hidden continuity.
- Current catalogs top out below one million context tokens, so the proxy does
  **not** advertise `gpt[1m]`, `gpt-pro[1m]`, or `gpt-ent[1m]`. If Claude cached
  an older `[1m]` entry, remove `~/.claude/cache/gateway-models.json` and restart
  Claude Code. Do not manually request a `[1m]` alias that is not listed.
- `/count_tokens` uses the last provider input total for that isolated session
  when available; otherwise it returns the unscaled local `o200k_base` count.

## Limits, metering, and retention

Global and per-subscription concurrency/RPM counters are independent. A local
limit does not strike a provider breaker. On a pin, local exhaustion returns
Anthropic 429 with `Retry-After` and makes no upstream call. On the overflow
alias, an unavailable Pro target can make Enterprise eligible; continuity is
dropped before the Enterprise request.

Usage is recorded only after a forwarded request produces provider usage.
Pre-forward 401/403/404 responses, `needs-reauth`, and client-canceled 499s are
not metered. Provider token counts are stored unscaled and split by subscription
and actual model. Request logs are sanitized and do not contain bearer tokens,
client keys, account IDs, raw bodies, encrypted reasoning, or thinking
signatures.

```bash
DATA_DIR='<absolute-data-dir>' ./bin/codex-proxy usage summary
```

The summary reports requests, input, output, cache read/write, and cache-hit
ratio for each subscription and actual model. Default retention is about 18
months for usage and 30 days for request logs.

## Troubleshooting

| Symptom | Check and recovery |
|---|---|
| Startup reports an unknown config field | The schema is strict. Remove discarded/typo keys; do not expect silent ignore. |
| Startup reports data/key permissions | Confirm the exact `$DATA_DIR` is an ordinary `0700` directory and the DB/key files are regular `0600` files, not symlinks. |
| Startup says the credential key is missing or authentication failed | Stop. Restore the matching `codex-proxy.db` and `credentials.key` from the same backup. Never generate a replacement beside existing encrypted rows. |
| Import says invalid credential input | Confirm the selected regular file is the intended ChatGPT-mode `auth.json`, not an API-key or keychain-only credential. Do not edit it in place for the proxy. |
| Import says credential already imported | The same source/account cannot back both subscriptions. Produce a distinct account login or a legitimately refreshed source file. |
| `/health` is 200 but `/ready` is 503 | The process is alive but neither subscription is `ok`. Inspect `auth status`, `/providers/auth`, and the startup probe warnings. |
| A subscription is `needs-reauth` | Reauthenticate that account outside the proxy, then import its changed `auth.json`. The sibling remains isolated and may stay ready. |
| A subscription is `unknown` | Its probe failed for a non-auth reason. Check connectivity and sanitized logs; do not copy the sibling's credential or catalog. |
| Enterprise plan displays `business` | Expected upstream metadata. Continue using topology name `enterprise` in config, routes, and commands. |
| Anthropic 401 | Confirm the `cdx_` key is active and supplied as `x-api-key`/`ANTHROPIC_API_KEY`. A provider-auth 401 on a pin can also mean that subscription needs reauthentication. |
| Anthropic 404 on a pin | The alias has no target left after the pin, catalog, surface, and denylist filters. Use `gpt-pro` with Pro or `gpt-ent` with Enterprise and inspect catalogs. |
| Anthropic 429 | Check `Retry-After`, local RPM/concurrency settings, and breaker state. `0` means unlimited; use `1`, not `0`, when deliberately testing overflow. |
| Anthropic 499 | The client disconnected and the upstream request was canceled. This does not strike a breaker or create usage. |
| Repeated cache misses | Keep the same Claude session, alias, effort, tools, and model-visible prefix. A hit is not guaranteed by ChatGPT. |
| Thinking has no signature | `signature.key` was unavailable/invalid. Restore secure key handling; continuity is intentionally disabled rather than guessed. |
| A stale `[1m]` alias appears | Remove Claude's gateway-model cache file and restart Claude Code; current captured catalogs do not qualify for `[1m]`. |

## Verification and live-cost warning

Hermetic verification:

```bash
make verify
make test-race
git diff --check
```

The final live gate is manual, never CI: one minimal turn on each pin, one
forced overflow confirmation, one canceled-turn 499 check, `subscriptions
health`, `usage summary`, and the Agent SDK boundary above. To force overflow
without corrupting credentials, temporarily set Pro `rpm_limit: 1` and send a
second overflow request in the same RPM window; `0` is unlimited. Restore the
reviewed config immediately afterward.

Every live prompt can consume subscription quota and may expose prompt/tool
content to ChatGPT. Keep acceptance prompts minimal, do not repeat Enterprise
inference unnecessarily, and obtain explicit owner approval before the live
gate.

Deferred and explicitly excluded work is tracked in
[`docs/DEFERRED.md`](docs/DEFERRED.md).

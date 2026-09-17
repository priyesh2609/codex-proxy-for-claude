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

OAuth rotation is serialized per data directory and subscription, including
across `serve`, `auth probe`, and multiple local server processes. Persistent
`oauth-refresh-<subscription>.lock` files are ordinary `0600` coordination
files; do not remove or replace them while any process uses that data directory.
The kernel releases a held advisory lock if its owning process exits.

Source credential JSON files are read-only import inputs. They are never copied,
modified, deleted, logged, or committed. Imported tokens are encrypted in a
custom SQLite store. There is no shared `CODEX_HOME` and no proxy-managed
login, reauthentication, or logout flow.

The client-facing v1 routes are:

| Route | Purpose |
|---|---|
| `POST /anthropic/v1/messages` | Bare alias routing; streaming and buffered responses. |
| `POST /anthropic/v1/messages/count_tokens` | Session-aware local token estimate. |
| `GET /anthropic/v1/models` | Legacy aliases plus live account/model/tier variants for both subscriptions. |
| `GET /anthropic/v1/models/{id}` | One currently eligible legacy or generated model. |
| `POST /s/{subscription}/anthropic/v1/messages` | The messages route, with `{subscription}` exactly `pro` or `enterprise`. |
| `POST /s/{subscription}/anthropic/v1/messages/count_tokens` | The token-count route, hard-filtered to the named subscription. |
| `GET /s/{subscription}/anthropic/v1/models` | Legacy aliases plus live variants hard-filtered to the named subscription. |
| `GET /s/{subscription}/anthropic/v1/models/{id}` | One model after the named-subscription filter. |
| `GET /health` | Process liveness; unauthenticated. |
| `GET /ready` | Provider readiness; unauthenticated. |
| `GET /providers/auth` | Per-subscription auth/plan and breaker snapshot; unauthenticated. |

The checked-in legacy aliases are `gpt-pro`, `gpt-ent`, and `gpt`. The proxy
also derives Claude-discoverable model IDs from each subscription's current
catalog, for example `gpt-claude-pro-5-6-sol-normal` and
`gpt-claude-ent-5-6-sol-fast`. Generated IDs are hard-bound to the account in
their name. Clients cannot send a raw `subscription:model` target. The commands `codex-proxy subscriptions
health` and `codex-proxy usage summary`, and the Anthropic routes above, are the
final v1 contract; do not substitute other flags or route names.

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
| `denylist` | Exact deny entries filtered after catalog membership. | Each entry may be either a bare model ID such as `gpt-5.5` or a full target ID such as `pro:gpt-5.5`; both match exactly, without glob or substring behavior. The checked-in policy is `[]`; selecting and shipping a reviewed non-empty policy is deferred. |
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
| `settings.circuit_backoff_factor` | Reopen-duration multiplier. | Must be finite and at least `1`; zero has no approved meaning. |
| `settings.circuit_max_open_ms` | Maximum circuit-open interval. | Must be positive and at least `circuit_open_ms`; zero has no approved meaning. |
| `settings.circuit_jitter_fraction` | Randomizes reopen timing. | Must be finite in `[0,1]`; `0` removes jitter but does not disable the breaker. |
| `settings.affinity_idle_ttl` | Idle lifetime for multi-target session affinity and in-memory continuity state. | Use a positive duration. Zero is not a supported way to disable isolation or affinity. |
| `settings.log_format` | Structured log formatting policy. | Use `auto`; empty has no documented meaning. |
| `settings.usage_retention` | Intended final usage-row pruning horizon; default `13152h` (about 18 months). | Use a positive duration; zero has no approved keep-forever meaning. Startup and periodic pruning must be validated on the integrated release. |
| `settings.log_retention` | Intended final request-log pruning horizon; default `720h` (30 days). | Use a positive duration; zero has no approved keep-forever meaning. Startup and periodic pruning must be validated on the integrated release. |
| `settings.error_diagnostics_enabled` | Temporary sanitized error-only JSONL diagnostics. | Checked in as `true` for initial stabilization; disable after the debugging period. |
| `settings.error_diagnostics_retention` | Local error-diagnostics retention horizon. | `168h` (7 days); must be positive. |
| `settings.error_diagnostics_max_bytes` | Per-file cap before one-generation rotation. | `10485760` (10 MiB); the active file rotates to `.1`. |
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
sibling. If `serve` is running, stop it cleanly before re-import and restart it
afterward so the boot probe reloads the selected subscription immediately;
waiting for its next configured probe is valid but not preferred operationally.

Inspect masked local state without making an inference call:

```bash
DATA_DIR='<absolute-data-dir>' ./bin/codex-proxy auth status
```

`auth probe --subscription <pro|enterprise>` performs a live OAuth refresh and
updates encrypted state; reserve it for an intentional operator check. It is
not a login command and it does not read or modify the source auth file. A probe
may safely overlap a running server because refresh rotation is serialized for
that subscription; Pro and Enterprise retain independent locks.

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
settings. Claude Code `2.1.273` was validated live against the Pro pin for a
streamed text response, a least-privilege `Read` tool loop, and mid-stream
cancellation. The cancellation was recorded as client HTTP 499, created no
usage row, and left both provider breakers closed.

In that version, `--bare` is minimal mode: it skips hooks, LSP, plugin sync,
attribution, auto-memory, background prefetches, keychain reads, and automatic
`CLAUDE.md` discovery, and sets `CLAUDE_CODE_SIMPLE=1`. Anthropic authentication
is strictly `ANTHROPIC_API_KEY` or an explicitly supplied `apiKeyHelper`; OAuth
and keychain auth are never read. Skills can still resolve in bare mode, so the
commands below also use `--disable-slash-commands`. Required context must be
provided explicitly.

The public connection profiles remain:

| Profile | Command-scoped base URL | Explicit model | Live-use budget |
|---|---|---|---|
| Pro pin | `http://127.0.0.1:10001/s/pro/anthropic` | `gpt-pro` | Routine testing, repeated regression, cancellation, Claude CLI, and Agent SDK. |
| Enterprise pin | `http://127.0.0.1:10001/s/enterprise/anthropic` | `gpt-ent` | Live budget exhausted; the original and targeted-retry ledgers are consumed, neither scenario passed, and no rerun is authorized. |
| Overflow | `http://127.0.0.1:10001/anthropic` | `gpt` | Live budget exhausted; the ledger is consumed, Enterprise was not attempted, and no rerun is authorized. |

### Interactive gateway model discovery

Use the bare route to make both subscription catalogs available to Claude
Code, enable gateway discovery, and choose the generated model with `/model`.
Do not set `ANTHROPIC_DEFAULT_MODEL` or `ANTHROPIC_MODEL`; the selected model ID
already fixes the account, upstream model, speed tier, and optional context
variant.

```zsh
export CLAUDE_CODE_ENABLE_GATEWAY_MODEL_DISCOVERY=1
export ANTHROPIC_BASE_URL='http://127.0.0.1:10001/anthropic'
export ANTHROPIC_API_KEY="$CODEX_PROXY_CLIENT_KEY"
unset ANTHROPIC_DEFAULT_MODEL ANTHROPIC_MODEL
claude --dangerously-skip-permissions
```

Claude Code discovers IDs containing `claude` from `GET /v1/models?limit=1000`.
The legacy IDs remain callable but are intentionally not discovery IDs. The
live catalog is authoritative: models appear only while that account reports
them with `visibility: list`, a positive input window, and eligibility under
the configured allowlist/denylist. The bare route lists both accounts; a pinned
route lists only its account.

Generated `normal` models send upstream `service_tier: default`; generated
`fast` models send `service_tier: priority`. A client-supplied `service_tier`
cannot override that selection. Explicit Claude effort is preserved exactly
and rejected before forwarding when the live model publishes a nonempty effort
allowlist that does not contain it.

When a live model reports `MaxContextTokens` greater than its standard
`MaxInputTokens`, discovery also exposes `-extended[1m]` companions for every
supported speed tier. `[1m]` is deliberately a Claude Code client hint, while
the `-extended` marker prevents Claude from folding the entry into the standard
model's picker row. Between the base window and 1M, metadata and enforcement
retain the exact live ceiling; at or above 1M, the client-facing profile is
capped at 1M and usage is scaled only when required. For example, the current
Pro Sol catalog produces:

```text
/model gpt-claude-pro-5-6-sol-normal-extended[1m]
/autocompact 761200
```

Claude treats `[1m]` as its extended-context profile and removes the suffix
before sending the Messages request. The proxy therefore maps the hidden
suffixless `...-extended` wire ID back to the advertised variant and enforces
the live 872K upstream ceiling. Older directly suffixed `[1m]`, `-long`, and
`claude-gpt-...` generated IDs remain callable for compatibility but are hidden
from discovery. A previously selected directly suffixed ID is ambiguous after
Claude removes its suffix, so refresh discovery and reselect the new
`-extended[1m]` entry.

Claude Code subtracts a 20K compaction-summary buffer from the configured
window. Therefore `/autocompact 761200` produces an effective 741,200-token
trigger, leaving 15% of 872K. After switching to a standard 272K variant, use
`/autocompact 251200` for an effective 231,200-token trigger. The slash-command
value does not follow `/model` automatically; change it whenever selecting or
switching window profiles. Extended-context usage remains the provider's
unscaled token count because the live ceiling is below a real 1M window.

Load the plaintext-once client key into a non-exported shell variable using a
hidden prompt. The key itself is not written into shell history:

```zsh
read -r -s 'CODEX_PROXY_CLIENT_KEY?codex-proxy client key: '
echo
```

### Pro-only text command

```bash
ANTHROPIC_BASE_URL='http://127.0.0.1:10001/s/pro/anthropic' \
ANTHROPIC_API_KEY="$CODEX_PROXY_CLIENT_KEY" \
claude --bare -p '<prompt>' --output-format stream-json \
  --verbose \
  --model 'gpt-pro' \
  --effort medium \
  --restricted \
  --tools "" \
  --allowed-tools "" \
  --disallowed-tools 'Bash,Edit,Read' \
  --permission-prompts none \
  --no-session-persistence \
  --disable-slash-commands \
  --no-chrome
```

Use this Pro-pinned form for text-only checks, repeated live regression, and
the basis of the cancellation check. The command above succeeded with streamed
output in Claude Code `2.1.273`.

The tool policy is deliberately redundant and least-privilege:

| Scenario | Recommended CLI policy |
|---|---|
| Text-only or cancellation | `--restricted --tools "" --allowed-tools "" --disallowed-tools 'Bash,Edit,Read' --permission-prompts none` |
| Controlled read-only tool loop | Run from an isolated directory containing only the non-secret fixture, then use `--restricted --tools 'Read' --allowed-tools 'Read' --disallowed-tools 'Bash,Edit' --permission-prompts none`. |

`--tools` defines what is exposed, `--allowed-tools` pre-approves only that
subset, and `--disallowed-tools` is an explicit deny belt. `--restricted`
removes code-running tools and confines file tools to the working directories;
do not add `--add-dir` for a Pro smoke. Enterprise acceptance does not use
Claude Code because version `2.1.273` can automatically retry API failures.

For the validated read-only tool loop, create a new private temporary directory
containing only one non-secret marker file, change into that directory, and run
the same command with this prompt and tool policy:

```bash
ANTHROPIC_BASE_URL='http://127.0.0.1:10001/s/pro/anthropic' \
ANTHROPIC_API_KEY="$CODEX_PROXY_CLIENT_KEY" \
claude --bare -p \
  'Use the Read tool exactly once to read marker.txt, then report its contents. Do not use any other tool.' \
  --output-format stream-json \
  --verbose \
  --model 'gpt-pro' \
  --effort medium \
  --restricted \
  --tools 'Read' \
  --allowed-tools 'Read' \
  --disallowed-tools 'Bash,Edit' \
  --permission-prompts none \
  --no-session-persistence \
  --disable-slash-commands \
  --no-chrome
```

For the validated cancellation path, use the text-only policy with a prompt
that produces a long streamed response, wait until at least one stream event is
visible, and press `Ctrl-C` once. Then verify a client-origin 499 request record,
no new usage row, and closed breakers. Never run cancellation on Enterprise or
the overflow alias.

For a consistent cache prefix, keep the model and effort explicit and stable
across turns. Changing effort midway is an expected cache miss.

### Claude Agent SDK — validated Pro-only envelope

The TypeScript Claude Agent SDK `0.3.274`, installed in an isolated temporary
directory rather than this repository or the global package set, was validated
against the Pro pin for text, a `Read`-only tool loop, and mid-stream
`AbortController` cancellation. The safe options are explicit: model
`gpt-pro`, permission mode `dontAsk`, permission prompts `none`, no setting
sources, an isolated `cwd`, and either no tools or only `Read` in both `tools`
and `allowedTools`.

Install the pinned package outside the repository, place only a non-secret
`marker.txt` in its isolated workspace, and run the verifier process with the
same command-scoped variables:

```bash
cd '<private-temporary-agent-sdk-directory>'
npm init -y
npm install --save-exact '@anthropic-ai/claude-agent-sdk@0.3.274'

ANTHROPIC_BASE_URL='http://127.0.0.1:10001/s/pro/anthropic' \
ANTHROPIC_API_KEY="$CODEX_PROXY_CLIENT_KEY" \
node './verify.mjs' '<text|tool|cancel>'
```

The verifier must call `query({prompt, options})`; set `abortController` in the
shared options, use `maxTurns: 1` with empty tool arrays for text/cancellation,
and use `maxTurns: 3`, `tools: ["Read"]`, and `allowedTools: ["Read"]` for the
tool loop. For cancellation, set `includePartialMessages: true` and call
`abortController.abort()` only after the first `stream_event`. Treat success as
the exact expected text/result or the observed abort—not merely a zero process
exit. Do not print the key, put it in a script, or write either variable into
global Claude/Codex settings. All SDK regression remains Pro-only.
The exact validated verifier shape and cleanup procedure are in
[`docs/OPERATIONS.md`](docs/OPERATIONS.md#pro-only-live-client-verification).

Clear the temporary shell value after the last check:

```bash
unset CODEX_PROXY_CLIENT_KEY
```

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
  subscription boundaries through hidden continuity. Historical tool calls
  remain valid compaction input when their definitions are no longer in the
  current request; they are normalized as inert history and are not restored
  to the current callable-tool registry.
- The model list reports the real input window for each account/model. A
  generated `-extended[1m]` variant appears when the same live target reports a
  larger `MaxContextTokens` value. It advertises that exact value below 1M and
  caps the client-facing profile at 1M when the live maximum reaches or exceeds
  1M. Client-facing 1M usage scaling activates only in the latter case;
  direct requests for a withdrawn context variant return 404 before upstream.
  If Claude cached a
  withdrawn entry, remove `~/.claude/cache/gateway-models.json` and restart
  Claude Code.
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

Summary rows are grouped by subscription plus actual model for requests, input,
output, cache read, and cache write. The cache-hit ratio is subscription-wide:
`sum(cache_read) / sum(input)`, or zero when that subscription has no input. Do
not interpret it as a per-model ratio.

The configured retention policy is about 18 months for usage and 30 days for
request logs. Intended final v1 behavior is pruning at startup and periodically
thereafter. The integration gate must validate both pruning paths before release;
until then, configured values are not proof that old rows were deleted.

During initial stabilization, failed requests also produce a sanitized line in
`$DATA_DIR/diagnostics/errors.jsonl` (`0600`, parent `0700`). The file rotates
at 10 MiB. Startup validates both generations and prunes expired records by
their event timestamps; periodic in-process maintenance rotates and removes
generations so the seven-day limit remains enforced without a restart. Records
include the request ID, route/model, provider error type/code/safe parameter,
translated request field presence, item counts, byte counts, and a body hash.
Stream failures additionally include a bounded failure kind/code, the last
valid upstream event, frames and payload bytes consumed, elapsed milliseconds,
whether downstream output was already committed, and Claude's requested output
token ceiling. An in-band SSE error includes the same request ID for direct
correlation.
They never include prompt/system text, tool arguments/results, authorization
headers, account identifiers, client keys, OAuth tokens, or encrypted reasoning.

Sentry delivery is optional and uses exactly the same sanitized error event.
No tracing, PII, attachments, HTTP request bodies, breadcrumbs, or success
events are sent. Set `SENTRY_DSN` only in the server process environment;
optional tags are `SENTRY_ENVIRONMENT` and `SENTRY_RELEASE`. With no DSN, the
local JSONL reporter remains active. To inspect a correlated failure:

```bash
tail -n 20 "$DATA_DIR/diagnostics/errors.jsonl"
```

## Troubleshooting

| Symptom | Check and recovery |
|---|---|
| Startup reports an unknown config field | The schema is strict. Remove discarded/typo keys; do not expect silent ignore. |
| Startup reports data/key permissions | Confirm the exact `$DATA_DIR` is an ordinary `0700` directory and the DB/key files are regular `0600` files, not symlinks. |
| Startup says the credential key is missing or authentication failed | Stop. Restore the matching `codex-proxy.db` and `credentials.key` from the same backup. Never generate a replacement beside existing encrypted rows. |
| Import says invalid credential input | Confirm the selected regular file is the intended ChatGPT-mode credential JSON, not an API-key or keychain-only credential. Do not edit it in place for the proxy. |
| Import says credential already imported | The same source/account cannot back both subscriptions. Produce a distinct account login or a legitimately refreshed source file. |
| `/health` is 200 but `/ready` is 503 | The process is alive but neither subscription is `ok`. Inspect `auth status`, `/providers/auth`, and the startup probe warnings. |
| A subscription is `needs-reauth` | Reauthenticate that account outside the proxy, stop `serve`, import its changed source file, then restart so the boot probe reloads it. The sibling remains isolated. |
| A subscription is `unknown` | Its probe failed for a non-auth reason. Check connectivity and sanitized logs; do not copy the sibling's credential or catalog. |
| Enterprise plan displays `business` | Expected upstream metadata. Continue using topology name `enterprise` in config, routes, and commands. |
| Anthropic 401 | Confirm the `cdx_` key is active and supplied as `x-api-key`/`ANTHROPIC_API_KEY`. A provider-auth 401 on a pin can also mean that subscription needs reauthentication. |
| Anthropic 404 on a pin | The alias has no target left after the pin, catalog, surface, and denylist filters. Use `gpt-pro` with Pro or `gpt-ent` with Enterprise and inspect catalogs. |
| Anthropic 429 | Check `Retry-After`, local RPM/concurrency settings, and breaker state. `0` means unlimited; use `1`, not `0`, when deliberately testing overflow. |
| Anthropic 499 | The client disconnected and the upstream request was canceled. This does not strike a breaker or create usage. |
| Anthropic 400 with a request ID | Find that exact ID in `$DATA_DIR/diagnostics/errors.jsonl`; compare `provider.param` with `request_shape.missing_required`. Share the one sanitized line, not the Claude transcript or auth files. |
| Existing conversation fails only during `/compact` | Confirm the server includes the historical-tool compaction fix and restart it. Compaction can replay tool calls from plugins, MCP servers, or team mode that are no longer in the current tool registry. |
| `Server error mid-response` near the end of `/compact` | Copy the `request_id` from Claude's error and find it in `$DATA_DIR/diagnostics/errors.jsonl`. Inspect `provider.kind`, `provider.code`, `stream.last_event`, `stream.elapsed_ms`, and `stream.committed`; these distinguish premature EOF/read failures, bounded SSE violations, terminal-shape rejection, and translator state failures without capturing conversation content. |
| Repeated cache misses | Keep the same Claude session, alias, effort, tools, and model-visible prefix. A hit is not guaranteed by ChatGPT. |
| Thinking has no signature | `signature.key` was unavailable/invalid. Restore secure key handling; continuity is intentionally disabled rather than guessed. |
| A stale `-long` or directly suffixed `[1m]` alias appears | Remove Claude's gateway-model cache file and restart Claude Code; both are now compatibility-only and advertised context variants use `-extended[1m]`. |

## Verification and live-cost warning

Hermetic verification:

```bash
make verify
make test-race
git diff --check
```

The final live gate was manual, never CI. Its three immutable ledgers are now
consumed, none of the scenarios passed live acceptance, and no rerun is
authorized. All repeatable regression, Claude CLI checks, Agent SDK checks, and
cancellation checks remain Pro-pinned.

| Selector | Consumed-ledger result | Acceptance |
|---|---|---|
| `enterprise-pinned` | Exactly one Enterprise inference was made. The provider returned text plus tool use without a thinking block. | The validator rejected it; did not pass. |
| `enterprise-pinned-retry` | The run stopped on a local `401` before upstream because the running process did not yet see the newly issued client key. This occurred before the later dynamic-key visibility fix. No Enterprise inference was made. | Did not pass. |
| `overflow` | Step 1 made exactly one Pro request and returned signed thinking plus text. The old validator rejected it, so the Enterprise step was not attempted. | Did not pass. |

The controller and validator rules below are retained for audit history. They
do not authorize another live run.

### Pro-only checks

The documented Claude Code `2.1.273` text, `Read`-only tool loop, and streamed
cancellation checks passed on the Pro pin. The TypeScript Claude Agent SDK
`0.3.274` also passed Pro-pinned text, the same least-privilege tool loop, and
mid-stream `AbortController` cancellation. For cancellation, confirm the server
record is client-origin 499, no usage row is added, and both breakers remain
closed. Any necessary rerun stays on Pro.

### Enterprise pin and targeted-retry history

Claude Code `2.1.273` can automatically retry an API failure, so it is forbidden
for this budgeted check. The owner-run, integration-gated **internal Go
acceptance controller** and its operating procedure live in
[`internal/acceptance`](internal/acceptance/README.md); it is not a public
`codex-proxy` command and is excluded from ordinary builds. The consumed runs
were separately armed and integration-gated.

Each scenario requires a private 256-bit nonce arm file tied to the running
proxy's startup ID. Before issuing its ephemeral `cdx_` key, the controller
atomically creates and syncs a permanent per-scenario ledger. That ledger is not
automatically deleted, so an inherited environment, `go test -count=N`, or an
accidental rerun cannot spend the Enterprise budget again.

The selector fails closed unless it is exactly `enterprise-pinned`,
`enterprise-pinned-retry`, or `overflow`. The root URL must use a numeric
loopback host, for example `http://127.0.0.1:10001`; names such as `localhost`
and non-loopback addresses are rejected. Read the non-secret startup/RPM
evidence only from `/health`:
`X-Codex-Proxy-Startup-ID`, `X-Codex-Proxy-Pro-RPM-Limit`, and
`X-Codex-Proxy-Pro-RPM-Used`. The startup ID must also match every inference
response. The arm file is a regular `0600` file with a fresh 32-byte nonce; the
controller creates the scenario ledger with `O_EXCL`, mode `0600`, before any
inference and never removes it.

The controller must use a retry-disabled client against the local
`/s/enterprise/anthropic/v1/messages` route and a fixed, non-secret session ID.
It must expose one synthetic function tool and issue exactly these two requests:

1. One streaming `gpt-ent` request with thinking enabled, high effort, automatic
   tool choice, and parallel tools disabled. The controlled prompt starts at
   `7` and applies `x = 3*x + 1` five times. Require exactly one non-empty,
   signed thinking block followed by exactly one `phase0_probe` tool use with
   `{"value":"1822"}`. Any text block, reversed order, or extra block fails the
   request. Preserve the returned thinking and tool-use blocks without
   alteration.
2. Only after request 1 succeeds, one streaming continuation containing those
   assistant blocks plus one deterministic `tool_result`, with further tool use
   disabled. Require final text exactly `PHASE0_OK`.

The fixed session IDs are `00000000-0000-4000-8000-000000000001` for the
original Enterprise-pinned scenario,
`00000000-0000-4000-8000-000000000003` for its targeted retry, and
`00000000-0000-4000-8000-000000000002` for overflow. The equivalent Pro-only
diagnostic uses `00000000-0000-4000-8000-000000000004`. Do not substitute a
production Claude session ID. The exact arming schema, tagged commands, and
stop conditions are in
[`internal/acceptance/README.md`](internal/acceptance/README.md).

The immutable `enterprise-pinned` ledger records exactly one Enterprise
inference. The provider returned text plus tool use without a thinking block,
so the validator rejected the response and no continuation was sent. The
immutable `enterprise-pinned-retry` ledger was then consumed by a local `401`
before upstream because the running process did not yet see the newly issued
client key. This occurred before the later dynamic-key visibility fix, and the
retry made no Enterprise inference. Neither selector passed acceptance.

The targeted-retry harness was configured to count both local Messages POSTs
and underlying Enterprise upstream POSTs, disable redirects and client retries,
and stop on any failed assertion or ambiguous trace. Both pinned ledgers now
exist and remain authoritative. A pre-upstream local failure does not reopen a
ledger; neither selector may be rerun.

### Overflow ledger and historical failover sequence

1. Copy the reviewed production config to a temporary, separately reviewed
   overflow-test config. Change only Pro `rpm_limit` from `0` to `1`; keep the
   Enterprise and alias definitions unchanged.
2. Stop the normal server cleanly. Start a fresh process with the temporary
   config and the same reviewed data directory. This creates a fresh local RPM
   window. Do not send any inference before the first request.
3. Use a separate scenario in the same internal Go acceptance controller, with
   automatic retries and redirects disabled, to send one text-only request to
   `/anthropic/v1/messages` with model `gpt`. Confirm from its counting transport,
   structured server record (`subscription=pro`), and usage-summary delta that
   it made exactly one Pro upstream POST. If Pro is not confirmed, stop without
   sending the second request.
4. Within that same RPM window, have the controller send exactly one more
   text-only request through the same route/model. Confirm exactly one Enterprise
   upstream POST, `subscription=enterprise`, and the Enterprise usage-summary
   delta. This pair is the one forced-overflow sequence; do not repeat it.
5. Stop the temporary server immediately, restore the normal reviewed config,
   restart in the normal process, and verify `/ready` plus `subscriptions
   health`. Restoration is mandatory even when the test fails.

The overflow controller sends exactly two local Messages requests and permits
exactly two upstream POSTs: first Pro, then Enterprise. Any `api_retry`, extra
attempt, timing-window rollover, or inconclusive evidence is a stop condition,
not permission to retry. Do not use Claude Code, the Agent SDK, `needs-reauth`,
logout, debug capture, or an Enterprise pin to force this test. Restore normal
operation and investigate offline instead of spending another Enterprise call.

The integration gate must also validate startup and periodic retention pruning,
`subscriptions health`, and `usage summary` grouping/ratio semantics without
additional Enterprise inference.

The overflow ledger is consumed. Step 1 made exactly one Pro request and
returned signed thinking plus text, but the old validator rejected that
response; the Enterprise step was never attempted. The original Enterprise
attempt, targeted retry, and overflow sequence all failed acceptance, all three
ledgers remain authoritative, and no rerun or additional Enterprise inference
is authorized.

Deferred and explicitly excluded work is tracked in
[`docs/DEFERRED.md`](docs/DEFERRED.md).

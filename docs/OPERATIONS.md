# Operations runbook

This runbook covers the local-only v1 data set. Commands use placeholders and
must be run only against the exact reviewed paths. Never place a real client
key, OAuth token, credential-encryption key, or signature key on a command line
or in shell history.

## State inventory

With the default `DATA_DIR=./data`, the runtime state is:

| Exact path | Required mode | Backup as a set? |
|---|---:|---|
| `./data/` | `0700` | Yes |
| `./data/codex-proxy.db` | `0600` | Yes |
| `./data/codex-proxy.db-wal` | `0600`, when present | Yes |
| `./data/codex-proxy.db-shm` | `0600`, when present | Yes |
| `./data/credentials.key` | `0600` | Yes; it must match the encrypted DB rows. |
| `./data/signature.key` | `0600` | Yes; keep signature behavior stable across restarts. |
| `./data/diagnostics/errors.jsonl` | `0600` | Optional operational evidence; sanitized errors only, 7-day retention. |
| `./data/diagnostics/errors.jsonl.1` | `0600` | One rotated 10 MiB generation when present. |

For a custom location, replace `./data` with the exact absolute `DATA_DIR`.
The Pro source `/Users/ppatel/.codex/auth.json` and Enterprise source
`/Users/ppatel/.codex/auth.accel.json` are not part of proxy state and are never
changed or removed by this runbook.

## Safe shutdown

For a foreground process, press `Ctrl-C`. For a supervised process, send
`SIGTERM` to the exact PID recorded by that supervisor. Do not use a broad
`pkill` pattern. The server stops accepting work, cancels lifecycle probes,
closes idle upstream connections, and has a 10-second graceful HTTP shutdown
window.

Before copying or moving state, confirm the process has exited and no process
has the exact database open:

```bash
lsof '<absolute-data-dir>/codex-proxy.db'
```

No output is the expected stopped state. Do not continue an offline backup or
restore while the file is open.

## Temporary error diagnostics

Initial deployments keep sanitized error diagnostics enabled in `config.yaml`.
Correlate Claude's `request_id` with the local record:

```bash
tail -n 20 '<absolute-data-dir>/diagnostics/errors.jsonl'
```

For a streamed failure, correlate Claude's displayed `request_id` and inspect
only the matching JSONL line. `provider.kind` and `provider.code` identify the
safe failure class; `stream.last_event`, `frames`, `bytes`, `elapsed_ms`, and
`committed` locate the failure within the upstream stream. The request shape
also records `requested_max_output_tokens`. None of these fields contain event
payloads, prompts, tool arguments/results, credentials, or encrypted reasoning.

The record contains structural counts, field presence, a request-body hash, and
safe provider error identifiers. It deliberately excludes all message content,
tool input/output, credentials, account IDs, headers, signatures, and encrypted
reasoning. Do not replace this mechanism with raw request-body logging.

Optional Sentry reporting is enabled only when the server process receives a
`SENTRY_DSN`. `SENTRY_ENVIRONMENT` and `SENTRY_RELEASE` are optional. Sentry
receives the same sanitized error-only record with PII, tracing, attachments,
breadcrumbs, and HTTP request capture disabled. Keep the DSN out of shell
history and checked-in files. Remove the environment variables to disable
Sentry; set `error_diagnostics_enabled: false` after the initial debugging
period to disable both sinks.

## Offline backup

Back up the complete data directory, not individual files selected from
different moments. This keeps SQLite sidecars and both keys in the same
snapshot. Store the archive on encrypted storage with access restricted to the
operator.

```bash
umask 077
tar -C '<absolute-parent-of-data-dir>' \
  -cpf '<absolute-backup-dir>/codex-proxy-data.tar' \
  '<data-dir-name>'
```

Verify that the archive contains the expected relative names without printing
file contents:

```bash
tar -tf '<absolute-backup-dir>/codex-proxy-data.tar'
```

At minimum it must contain `codex-proxy.db` and `credentials.key` beneath the
data directory. It should contain `signature.key` after thinking continuity has
been initialized. Preserve any `-wal`/`-shm` files that exist in the stopped
snapshot; do not combine them with a database from another backup.

## Offline restore

1. Stop the proxy and verify the exact destination DB is not open.
2. Keep the existing destination recoverable; do not overwrite it in place.
3. Extract the one selected archive into an empty staging parent.
4. Verify the directory is ordinary (not a symlink), then enforce `0700` on it
   and `0600` on the DB, sidecars, and key files.
5. Move the staged directory to the exact configured `DATA_DIR` as one unit.
6. Start the proxy with the reviewed `CONFIG_PATH` and validate local state
   before any inference.

Mode checks after restore:

```bash
stat -f '%Sp %N' '<absolute-data-dir>'
stat -f '%Sp %N' \
  '<absolute-data-dir>/codex-proxy.db' \
  '<absolute-data-dir>/credentials.key' \
  '<absolute-data-dir>/signature.key'
```

Validation after startup:

```bash
DATA_DIR='<absolute-data-dir>' ./bin/codex-proxy auth status
curl --fail --silent 'http://127.0.0.1:10001/health'
curl --silent --write-out '\nHTTP %{http_code}\n' 'http://127.0.0.1:10001/ready'
```

If encrypted rows and `credentials.key` do not match, startup fails closed. Do
not fix that by deleting or replacing the key. Stop and select the matching
backup set.

## Client-key rotation and revocation

The safe order is issue, update, verify, revoke:

```bash
DATA_DIR='<absolute-data-dir>' ./bin/codex-proxy keys issue \
  --user '<user>' \
  --device '<device>' \
  --application claude-code \
  --label '<rotation-label>'

DATA_DIR='<absolute-data-dir>' ./bin/codex-proxy keys list
DATA_DIR='<absolute-data-dir>' ./bin/codex-proxy keys revoke --id '<old-key-id>'
```

Capture the new plaintext once into an approved secret manager without placing
it on a command line. Validate it on `/health` plus one authenticated,
non-inference model-list request before revoking the old ID. Revoked plaintext
cannot be reactivated or recovered.

The optional `--pin-subscription` issuance field is metadata only in v1. A
client that must stay on one account must use the corresponding `/s/pro` or
`/s/enterprise` base URL.

## Pro-only live client verification

All commands in this section target only the Pro pin. They were validated with
Claude Code `2.1.273` and the TypeScript Claude Agent SDK `0.3.274`. Do not
substitute the Enterprise pin or bare overflow route, and do not write either
variable into global Claude/Codex settings.

For interactive use, set `CLAUDE_CODE_ENABLE_GATEWAY_MODEL_DISCOVERY=1`, then choose a
`gpt-claude-pro-...` model through `/model`. The Pro pin lists only
Pro-bound generated models. Leave `ANTHROPIC_DEFAULT_MODEL` and
`ANTHROPIC_MODEL` unset; `normal` and `fast` are trusted properties of the
selected model ID, not client-controlled request fields. The legacy `gpt-pro`
alias below remains useful for its frozen regression envelope.

For the current 872K Pro long-context Sol model, select and configure the 15%
reserve explicitly inside Claude Code:

```text
/model gpt-claude-pro-5-6-sol-normal-extended[1m]
/autocompact 761200
```

The `[1m]` suffix selects Claude Code's extended-context profile. Claude strips
that suffix before the Messages request, so the `-extended` marker both keeps
this entry separate from the standard picker row and gives the proxy an
unambiguous wire identity. The proxy enforces the live 872K upstream ceiling;
the Claude client profile itself remains the documented 1M mode. Hidden
directly suffixed `[1m]` and `-long` IDs remain callable only for compatibility.
A persisted old directly suffixed selection cannot be distinguished from a
standard selection after Claude strips it: refresh model discovery and reselect
the new `-extended[1m]` entry. Claude also reserves 20K tokens for the
compaction summary:
`761200` yields an effective 741,200-token trigger, leaving 15% of 872K. Use
`/autocompact 251200` after switching back to a standard 272K model; that yields
an effective 231,200-token trigger. The slash-command value does not change
automatically when `/model` changes. Whenever a standard model is the initial
selection or a later switch, run `/autocompact 251200` before the next prompt.
If a future live model reports at least 1M, the proxy caps this client-facing
profile at 1M and activates its usage normalization for that profile.

Compaction replays the conversation's historical tool calls. The proxy keeps
calls from tools that are no longer currently registered as inert Responses
input while exposing only the request's present tool definitions as callable.
This supports resumed conversations whose plugin, MCP, or team-tool set has
changed without silently making a retired tool callable again.

Large Claude Code sessions can also submit hundreds of current tool schemas.
The Responses API may repeat those definitions in its terminal SSE event, so
the upstream parser allows a bounded 16 MiB line/frame and a separate 32 MiB
aggregate response. A bound violation is recorded with a safe diagnostic code
(`sse_line_too_large`, `sse_frame_too_large`, or `sse_body_too_large`) without
capturing the response contents.

Read the plaintext-once proxy key into a non-exported shell variable without
echoing it or placing it in shell history:

```zsh
read -r -s 'CODEX_PROXY_CLIENT_KEY?codex-proxy client key: '
echo
```

The proven Claude Code text shape is command-scoped, streamed, and tool-free:

```bash
ANTHROPIC_BASE_URL='http://127.0.0.1:10001/s/pro/anthropic' \
ANTHROPIC_API_KEY="$CODEX_PROXY_CLIENT_KEY" \
claude --bare -p '<non-sensitive prompt>' \
  --model 'gpt-pro' \
  --output-format stream-json \
  --verbose \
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

For the proven least-privilege tool loop, create a new mode-`0700` temporary
directory containing only a non-secret `marker.txt`, change into it, and use
the same command with `--tools 'Read' --allowed-tools 'Read'
--disallowed-tools 'Bash,Edit'`. The prompt must require exactly one `Read` of
`marker.txt`; confirm one tool use, one result, and the expected marker text.
Do not add another working directory or expose Bash/Edit.

For Claude Code cancellation, use the tool-free command with a long-response
prompt, wait for the first streamed event, and press `Ctrl-C` once. Confirm the
request record is status 499 with origin `client`, no usage row was added, and
both breakers remain closed. The live check produced all three outcomes.

For the Agent SDK, create a different mode-`0700` temporary directory and an
isolated workspace containing only a known, non-secret marker:

```bash
SDK_VERIFY_DIR="$(mktemp -d "${TMPDIR:-/tmp}/codex-proxy-agent-sdk.XXXXXX")"
chmod 0700 "$SDK_VERIFY_DIR"
cd "$SDK_VERIFY_DIR"
npm init -y
npm install --save-exact '@anthropic-ai/claude-agent-sdk@0.3.274'
mkdir -m 0700 workspace
printf '%s\n' 'codex-proxy-agent-sdk-marker' > workspace/marker.txt
```

Save the following as `verify.mjs` in that directory. This file contains no
key:

```javascript
import { query } from "@anthropic-ai/claude-agent-sdk";

const mode = process.argv[2];
if (!process.env.ANTHROPIC_BASE_URL || !process.env.ANTHROPIC_API_KEY) {
  throw new Error("proxy environment is required");
}

const abortController = new AbortController();
const toolMode = mode === "tool";
const options = {
  abortController,
  cwd: new URL("./workspace/", import.meta.url).pathname,
  env: {
    ...process.env,
    CLAUDE_AGENT_SDK_CLIENT_APP: "codex-proxy-verification/1.0",
  },
  maxTurns: toolMode ? 3 : 1,
  model: "gpt-pro",
  pathToClaudeCodeExecutable: "/opt/homebrew/bin/claude",
  permissionMode: "dontAsk",
  permissionPrompts: "none",
  settingSources: [],
  tools: toolMode ? ["Read"] : [],
  allowedTools: toolMode ? ["Read"] : [],
  includePartialMessages: mode === "cancel",
};

const prompts = {
  text: "Reply with exactly SDK_TEXT_OK and nothing else.",
  tool: "Use the Read tool exactly once to read marker.txt, then reply with exactly SDK_TOOL_OK followed by a colon and the file contents. Do not use any other tool.",
  cancel: "Write a very long response of at least 5000 words, starting with SDK_CANCEL_STREAM.",
};
if (!(mode in prompts)) throw new Error("mode must be text, tool, or cancel");

let result;
let sawRead = false;
let sawToolResult = false;
let sawPartial = false;
try {
  for await (const message of query({ prompt: prompts[mode], options })) {
    if (message.type === "assistant") {
      sawRead ||= (message.message.content ?? []).some(
        (block) => block.type === "tool_use" && block.name === "Read",
      );
    }
    if (message.type === "user") {
      const content = message.message?.content ?? [];
      sawToolResult ||= Array.isArray(content) && content.some(
        (block) => block.type === "tool_result"
      );
    }
    if (mode === "cancel" && message.type === "stream_event") {
      sawPartial = true;
      abortController.abort();
    }
    if (message.type === "result") result = message;
  }
} catch (error) {
  if (!abortController.signal.aborted) throw error;
}

if (mode === "text" &&
    (!result || result.subtype !== "success" || result.is_error ||
     result.result.trim() !== "SDK_TEXT_OK")) {
  throw new Error("text verification failed");
}
if (mode === "tool" &&
    (!result || result.subtype !== "success" || result.is_error ||
     !sawRead || !sawToolResult ||
     !result.result.includes("SDK_TOOL_OK:codex-proxy-agent-sdk-marker"))) {
  throw new Error("tool verification failed");
}
if (mode === "cancel" &&
    (!sawPartial || !abortController.signal.aborted)) {
  throw new Error("cancellation verification failed");
}
```

Confirm `command -v claude` is `/opt/homebrew/bin/claude` or update only the
script's explicit executable path to the locally reviewed binary. From the SDK
temporary directory, run each Pro-only mode separately:

```bash
ANTHROPIC_BASE_URL='http://127.0.0.1:10001/s/pro/anthropic' \
ANTHROPIC_API_KEY="$CODEX_PROXY_CLIENT_KEY" \
node './verify.mjs' '<text|tool|cancel>'
```

The validated text and `Read` loop returned successful SDK result messages; the
cancellation mode aborted with `AbortController` after a partial stream event.
Remove both temporary verification directories after inspection and clear the
shell variable:

```bash
unset CODEX_PROXY_CLIENT_KEY
```

## Enterprise live-acceptance ledger status

No Enterprise-bearing acceptance gate remains authorized. The original
`enterprise-pinned` selector consumed exactly one Enterprise inference, but the
provider returned text plus tool use without a thinking block and the validator
rejected it. The `enterprise-pinned-retry` selector was consumed by a local
`401` before upstream because the running process did not yet see the newly
issued client key; this was before the later dynamic-key visibility fix, and it
made no Enterprise inference. The `overflow` selector was consumed after step
1 made exactly one Pro request and returned signed thinking plus text; the old
validator rejected that response, so Enterprise was not attempted. None of the
three scenarios passed acceptance, and no rerun is authorized.

The guard mechanics below are retained for audit history only; they do not
authorize another live run. The runner is excluded from normal builds by the
`liveacceptance` build tag and is documented in
[`internal/acceptance/README.md`](../internal/acceptance/README.md).

The controller fails closed unless the scenario selector is exactly
`enterprise-pinned`, `enterprise-pinned-retry`, or `overflow`. Its root URL
must have a numeric loopback host, such as `http://127.0.0.1:10001`;
`localhost`, userinfo, query strings, fragments, and non-loopback addresses are
rejected. Before arming, an operator reads these non-secret headers from the
loopback `/health` response:

- `X-Codex-Proxy-Startup-ID`
- `X-Codex-Proxy-Pro-RPM-Limit`
- `X-Codex-Proxy-Pro-RPM-Used`

The 32-lowercase-hex startup ID is also required on every Anthropic response.
The overflow scenario additionally requires an effective Pro RPM limit of
exactly `1` and a used count of exactly `0` at preflight.

Each separately approved scenario requires a regular mode-`0600` arm file with
its exact scenario, current startup ID, and a fresh 64-lowercase-hex nonce from
32 random bytes. Before issuing the ephemeral key or sending inference, the
runner atomically creates a permanent mode-`0600` ledger using `O_EXCL`, syncs
it, and removes the arm file. It never deletes the ledger; a failed or completed
scenario remains consumed. The ledger stores the scenario, startup ID, nonce
SHA-256, and timestamp—never a client key or upstream credential.

The deterministic pinned contract enables thinking and high effort, then asks
the model to start at `7` and apply `x = 3*x + 1` exactly five times. The first
stream must contain exactly one non-empty, signed thinking block followed by
exactly one `phase0_probe` tool use with `{"value":"1822"}`; text or any other
block fails validation. The second request preserves those assistant blocks,
supplies the controlled tool result with further tool use disabled, and requires
final text exactly `PHASE0_OK`.

The original Enterprise pin uses session ID
`00000000-0000-4000-8000-000000000001`; its targeted retry uses
`00000000-0000-4000-8000-000000000003`; overflow uses
`00000000-0000-4000-8000-000000000002`. The Pro-only rehearsal of the same
two-turn contract uses `00000000-0000-4000-8000-000000000004`. None accepts a
production Claude session ID. The controller owns a retry-disabled,
redirect-refusing HTTP client and revokes its in-memory ephemeral key on return.

All three immutable ledgers are consumed and must never be removed or rerun,
including the targeted retry that made no upstream request and the overflow
sequence that never reached its Enterprise step. A local failure or validation
failure does not reopen an immutable ledger.

## Subscription credential refresh

When a provider reports `needs-reauth`:

1. Reauthenticate the intended Pro or Enterprise source outside the proxy.
2. Confirm the other subscription still uses a distinct source file and
   account.
3. Stop `serve` cleanly and verify the process has exited.
4. Re-run `auth import` for only the affected subscription and its exact changed
   source path.
5. Check `auth status`, then restart `serve` with the reviewed config so its
   boot probe reloads the selected subscription immediately. Waiting for the
   next configured probe is valid but not the preferred operator path.

Import is atomic and advances only the selected subscription's generation. The
source file remains read-only. `auth probe --subscription <name>` is a live
refresh operation, not reauthentication; use it only intentionally.

Refresh operations use persistent `0600` advisory-lock files in the data
directory, one for Pro and one for Enterprise. This serializes token rotation
across the running server, `auth probe`, and any second local server process
sharing that exact data directory without blocking the sibling subscription.
Do not delete or replace these files while a process is running. A crashed
process does not leave the lock held; the operating system releases it when the
descriptor closes. Status transitions are also conditional on the credential
generation and state observed before a probe, so a delayed failure or success
cannot quarantine or revive a newer generation.

There is no supported CLI to delete an encrypted subscription row or rotate
`credentials.key`/`signature.key` in place. Never edit SQLite manually. If a
master key may be compromised, revoke the upstream sessions, stop the proxy,
quarantine the entire exact data directory, initialize a fresh data directory,
and re-import both accounts under an explicitly reviewed incident plan.

## Safe cleanup and decommissioning

- `make clean` removes only `bin/codex-proxy` and Go test cache. It does not
  delete `$DATA_DIR`, config, backups, or source auth files.
- For a recoverable local cleanup, stop the server and move the entire exact
  data directory to a named quarantine path on encrypted storage. Do not use a
  wildcard and do not move only the DB or only a key.
- Before permanent destruction, verify a restore from the intended backup,
  revoke all `cdx_` IDs and upstream sessions, and obtain explicit owner
  approval for the exact data and backup paths.
- Never delete, rename, chmod, or rewrite either source credential file as part
  of proxy cleanup.
- The intended final policy prunes logs and usage at startup and periodically
  according to `settings.log_retention` and `settings.usage_retention`.
  Validate both pruning paths on the integrated release; configured durations
  alone are not deletion evidence. Raw prompts and secret material must never
  be retained.

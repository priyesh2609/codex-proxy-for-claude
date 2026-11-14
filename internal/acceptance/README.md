# Internal live acceptance harness

This package holds the isolated native + Pro gateway acceptance harness
reserved for the final local acceptance run (plan Task 17 builds and proves it
hermetically; Task 19 is the single owner-approved live run). It is not exposed
through `codex-proxy`, is never a Make target, and never runs in CI.

## Policy

Current policy (multi-provider gateway, spec §2 item 13 and §15.3): this
release authorizes **zero Enterprise-bearing inference**. Live validation runs
the composed gateway on the isolated port `127.0.0.1:11001` (or another
verified free loopback port, never the normal port) with fresh `0700`
directories; it never stops, replaces, or targets the operator's normal
process, never opens the normal data directory, never reads Codex settings,
and writes global Claude settings only to put back a `/model` choice that
Claude Code itself persisted during the run. Codex inference uses only one exact
Pro-generated `gpt-claude-pro-...-normal` alias typed with `/model <alias>`
(amendment A1). The bare overflow alias, every Enterprise-pinned or
Enterprise-generated alias, and the pinned `/s/...` routes are forbidden, and
Claude Code keeps its own subscription login: `ANTHROPIC_API_KEY` and
`ANTHROPIC_AUTH_TOKEN` must remain unset, and the run fails if either is
present.

## The one live entry point

`TestGatewayLiveAcceptance` (in `gateway_live_test.go`) is the sole live test.
It exists only in a `liveacceptance`-tagged build, fails (never skips) unless
`CODEX_PROXY_GATEWAY_ACCEPTANCE` is exactly `1`, and reads only two other
non-secret inputs: `CODEX_PROXY_PRO_AUTH_FILE` and
`CODEX_PROXY_LIVE_EVIDENCE_STAGE`. The tagged `TestMain` runs the shared
pre-secret bootstrap (`security.Bootstrap`: a one-time `GOTRACEBACK=none`
re-exec and a verified zero core limit) as its first statement, seals fd 2,
installs the fixed SIGQUIT handler and panic boundary, and stops signal
handling only after every test returned.

The controller (`runGatewayAcceptance` in `gateway_controller.go`) refuses, in
order, before any provider work:

1. a wrong arming value or an inherited Anthropic auth override, base URL,
   custom header, proxy, normal `DATA_DIR`/`CONFIG_PATH`/`PORT`, runtime secret
   override, or any Enterprise-named variable;
2. a stage that is not a fresh capture stage — the stage's `attempt.json` is
   the one-shot ledger, created with `O_EXCL` before the auth file is read, so
   a stage can never run twice (including under `-test.count=N`);
3. an auth source that is not an owner-only regular file, or whose access
   token JWT `exp` is under 45 minutes away — longer than the 40-minute run
   plus teardown (local parse only; no refresh);
4. an installed Claude Code that fails the single `internal/claudecli`
   version/help validator;
5. any configuration other than the generated Pro-only, alias-free one, and
   any listener that is not loopback or is the normal port.

Before the attempt is consumed it records a preimage (existence, kind, size,
mode, SHA-256, and the bytes of each regular file; links never followed) of
the operator's global `settings.json` and `settings.local.json` under
`$HOME/.claude`. Claude Code `2.1.282` may persist a `/model` choice there, so
after teardown on every path a regular file whose only difference is its
top-level `model` member (or a new file holding only that member) is put back
to its exact bytes and mode (same-directory temporary file, fsync, rename; a
new file is removed) and the preimage is re-verified before anything is
published. Any other difference, including an edit from another Claude Code
session, a removed file, or any symlink, is left untouched and fails the run
with `global_claude_settings_changed` (an unreadable file fails first with
`global_claude_settings_unreadable`), and no record can be published. Close
other Claude Code sessions before the run so none of them edits the settings.

It then imports the Pro source read-only (proving it byte- and
inode-unchanged afterwards), issues an ephemeral key, composes the production
runtime in process with a fail-closed no-refresh OAuth client, checks the
startup ID on every probe, reads discovery by a direct authenticated call, and
drives plain interactive `claude` on a bounded PTY through the Phase 0
closed-environment launcher (key on an fd-3 pipe; `--bare` and permission
bypass are rejected). The scripted conversation is: a native turn, `/model
<Pro alias>`, a Codex turn, one Codex `Read` of a workspace fixture (at most
one permission approval, only for that file), `/model default`, a native turn
that must recall the Codex tool result across the boundary, `/context`, and
`/exit`. Teardown always reaps Claude, stops the gateway, revokes the key,
scans both directory trees plus every in-memory capture for the auth values,
the key, and the scanner grammars, zeroes buffers, and only then deletes the
directories. Only when everything passed does it publish one `0600`,
content-addressed, closed-schema record into the stage.

The historical Enterprise/overflow runners and the Pro-pinned diagnostic were
removed from the live surface. Their scenario code survives only as hermetic
fixtures in `scenarios_test.go`, and `RunArmed`/`ConsumeArm` refuse every
scenario.

## Running it (Task 19 only)

First take the offline preimage backup of the global Claude settings with
the manual procedure in `docs/OPERATIONS.md` (`scripts/claude-settings-preimage.sh
capture --settings <file> --backup <new-dir> --offline`, then `verify`). The
run restores any `/model` choice Claude Code persists, but if it ever reports
`global_claude_settings_changed`, restore the settings from that preimage
backup with the documented manual rollback before anything else.

Also check by hand during the owner-run session (not asserted by the
harness): an Anthropic-to-Codex handoff succeeds under subscription OAuth
(S114 identity block); summaries of sessions with tool history are accepted;
title and quota calls carry the session header and do not move the binding;
and a Codex-to-Claude switch right after interrupting a Codex tool call with
Esc (`/model claude-...`, then "continue") is accepted rather than rejected
with a 400 about a missing thinking block. If it is rejected, `/model` back
to the Codex alias recovers the session.

Then, only with explicit owner approval, from the repository root, with Go on
`PATH`, `claude` (any build whose `--help` still offers `--setting-sources`,
`--strict-mcp-config`, and `--permission-mode` with `manual`; the evidence
records the build) installed and logged in, and no Anthropic auth
override set, the wrapper compiles the tagged test binary, the sanitizer, and
the scanner unarmed, verifies them, then runs the single paid pipeline and
prints only the validated stage path:

```sh
gateway_live_stage_dir="$(scripts/run-live-acceptance.sh capture \
  --pro-auth-file '<absolute-pro-auth-file>')"
```

The evidence lifecycle then uses `cmd/gateway-acceptance`:

```sh
mise exec -- go run ./cmd/gateway-acceptance live-evidence verify --stage "$gateway_live_stage_dir"
scripts/run-live-acceptance.sh secret-scan --stage "$gateway_live_stage_dir" --repo "$(pwd -P)"
mise exec -- go run ./cmd/gateway-acceptance live-evidence append --stage "$gateway_live_stage_dir" --dest docs/PHASE0-GO-NO-GO.md
mise exec -- go run ./cmd/gateway-acceptance live-evidence rollback-append --stage "$gateway_live_stage_dir" --dest docs/PHASE0-GO-NO-GO.md
mise exec -- go run ./cmd/gateway-acceptance live-evidence abandon --stage "$gateway_live_stage_dir"
mise exec -- go run ./cmd/gateway-acceptance live-evidence finalize --stage "$gateway_live_stage_dir" --evidence-commit '<commit>'
```

`rollback-append` works only while the append is uncommitted; `abandon` only
with no active append; `finalize` only for the exact commit whose single
parent holds the recorded prior bytes and which changes only the evidence
document to prior bytes plus this record. Every command prints one closed code.

## Hermetic proof

`go test ./internal/acceptance ./cmd/gateway-acceptance` (part of `make
test`) proves the harness with fakes and `httptest` only: the PTY driver
against fake children (timeout, prompt mismatch, bounded capture, crash,
forbidden output, one approval, process-group cleanup), the full controller
with a fake gateway and fake Claude, every guard, the static live-surface
scan, the wrapper contract, crash privacy of both bootstrapped processes, and
every evidence write/fsync/rename/append/rollback/abandon/finalize boundary.
The tagged build is vetted and its crash canaries run without the arming
variable; nothing in the hermetic suite reads a credential or reaches a
provider.

## Historical record (audit only)

The three historical ledgers — `enterprise-pinned`, `enterprise-pinned-retry`,
and `overflow` — were consumed against the operator's normal proxy before the
isolation rule existed, and none passed. They are authoritative, are never
reset, reused, or re-armed, and no rerun is authorized; their invocations are
not reproduced here. In summary: the original Enterprise pin made exactly one
Enterprise inference whose response had text plus a tool use without a
thinking block, so the validator rejected it before any continuation (session
`00000000-0000-4000-8000-000000000001`). The targeted retry was consumed by a
local `401` before upstream because the running process did not yet see the
newly issued key; no Enterprise inference was made (session
`00000000-0000-4000-8000-000000000003`). The overflow run made one Pro request
that returned signed thinking plus text, which the old validator rejected; the
Enterprise step was not attempted (session
`00000000-0000-4000-8000-000000000002`). A separate Pro-only rehearsal of the
same two-turn contract used session `00000000-0000-4000-8000-000000000004`.
The deterministic two-turn contract (signed thinking, one `phase0_probe` tool
use with `{"value":"1822"}`, then exactly `PHASE0_OK`) remains in
`scenarios.go` as a route-agnostic fixture.

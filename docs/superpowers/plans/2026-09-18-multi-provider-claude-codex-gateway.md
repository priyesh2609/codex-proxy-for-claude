# Multi-Provider Claude and Codex Gateway Implementation Plan

> **For Codex:** REQUIRED SUB-SKILL: Use `superpowers:executing-plans` to
> execute this plan task by task. Use `superpowers:test-driven-development` for
> every behavior change, `superpowers:systematic-debugging` for every unexpected
> failure, and `superpowers:verification-before-completion` before any success
> claim.

**Status:** Approved for implementation by Priyesh on 2026-09-18. Block only
on Critical/Important execution findings; record minor findings for final
triage without reopening the design-review loop.

**Goal:** Extend the existing Go proxy so a single persistent Claude Code base
URL can switch seamlessly between native Anthropic models and the complete
Codex model catalogue while preserving credentials, wire behavior, context,
tools, thinking boundaries, metering, bounded resources, and operator safety.

**Architecture:** Keep the pinned Codex routes intact. Put a provider-neutral
gateway on the unpinned route, backed by an immutable Codex model registry, a
transparent fixed-origin Anthropic transport, the existing Codex adapter, and
a bounded session-transition coordinator. Claude credentials remain entirely
request-scoped; Codex credentials remain subscription-scoped. The gateway owns
dispatch and response-commit coordination, while provider adapters own only
their transports and translations.

**Tech stack:** Go 1.25.14 via mise, `net/http`, SQLite/WAL through
`modernc.org/sqlite`, existing Codex OAuth/translation packages, YAML v3,
Sentry Go, Go build tags for live acceptance, and deterministic JSON/SSE
fixtures.

**Binding design:**
`docs/superpowers/specs/2026-09-18-multi-provider-claude-codex-gateway-design.md`
at SHA-256
`369455948996674254bb3d50f496f5579e1a6877fd03b88338543af88fb2e4c7`.

**Review record:**
`docs/superpowers/reviews/2026-09-18-multi-provider-gateway-review.md`.

---

## Execution rules

- **Assumption: the current repository, existing Codex behavior, and supplied
  Pro auth path are authoritative; no Enterprise inference is authorized.**
- **Assumption: all live Claude credentials come from the launched Claude Code
  process; the proxy never stores, refreshes, fingerprints, or selects them.**
- **Assumption: the compatibility cutoff and exact production Anthropic origin
  in the spec remain unchanged during execution.**
- Do not modify global Claude or Codex settings. Use only command-scoped
  environment variables and fresh `0700` data directories.
- Run every literal command from the physical canonical repository root.
  Before Task 0 and each resumed shell set
  `gateway_repo_root="$(pwd -P)"`, then require
  `test "$PWD" = "$gateway_repo_root"` and
  `test "$gateway_repo_root" = "$(git rev-parse --show-toplevel)"`. Every
  scanner call uses `--repo "$gateway_repo_root"`; it never consumes a logical
  `$PWD` or shell-cleans a relative input. Tests enter through a symlinked CWD
  and prove the wrapper still passes only the physical root.
- On the target Darwin host, all retained live stages use the verified physical
  no-symlink parent `/private/tmp`, never the logical aliases `/tmp` or `/var`.
  Phase 0 accepts only `/private/tmp/codex-proxy-phase0.<six-safe-chars>` and
  live acceptance accepts only
  `/private/tmp/codex-proxy-live-evidence.<six-safe-chars>`; executable/temp
  roots are created and returned in the same physical namespace. Validate the
  parent by FD before creation and reject alias, substitution, owner, mode,
  link-count, or device/inode drift before every reuse.
- Never use port `10001` for Phase 0 or acceptance. Verify a free loopback port
  and complete the startup-ID handshake before any live request.
- Never put a credential in a command argument, log, fixture, snapshot,
  repository file, Sentry event, or shell history. Claude Code necessarily
  receives the local `cdx_` header through its command-scoped environment; on a
  local single-user machine that environment is inspectable by the same OS user
  for the lifetime of the Claude process. The launcher minimizes and bounds
  that exposure but does not claim an impossible process-environment secrecy
  guarantee.
- `/Users/ppatel/.codex/auth.json` is read-only input. Never open, import, or
  configure `/Users/ppatel/.codex/auth.accel.json` during this implementation.
- Test first. For a new package/API, create only the exact compiling interface
  skeleton and compile assertions first; then the behavioral red must fail by
  the named assertion, not by package absence, an unrelated missing symbol, or
  a baseline regression. A deliberately compile-only contract test may fail
  compilation only when the diagnostic names the exact contract symbol under
  test.
- Keep existing user changes. The primary agent owns shared contracts,
  migrations, `internal/cli/cli.go`, `config.yaml`, `Makefile`, integration,
  documentation, and conflict resolution.
- Create local recoverable commits after each coherent green task. Never push,
  publish, deploy, or open a PR.
- Every task's **Files** list is its staging allowlist. Before each commit,
  invoke `scripts/stage-exact.sh --task <id>`. The reviewed helper owns a
  closed task-to-path map, rejects directories, symlinks, missing required
  changes, already-staged paths outside the map, and every changed/untracked
  path outside the task allowlist, stages each mapped path literally,
  then compares the exact cached path set with the expected changed subset.
  Task 4 generated compatibility names are the sole dynamic exception: the
  helper accepts them only after the installed record names the same lowercase
  64-hex digests, the filenames match the closed grammar, and the bytes rehash
  to those names. A remediation ID `fix-<owner-task>` resolves to the exact
  closed allowlist of that already-declared owner task, stages only the
  currently changed subset of that list, and rejects every changed, untracked,
  or staged path outside it; no new path can be introduced by the `fix-`
  prefix. `--unstage-task <id>` is the sole recovery mode: an empty
  cache is a no-op; otherwise it first proves the cached set exactly matches
  that task map, removes only those index entries while preserving worktree
  bytes, and proves the cache is empty.
  Directory-wide staging and `git add -A` are forbidden.
- Task 0 must end with a clean worktree. Every later task starts from that clean
  checkpoint (or a clean isolated lane worktree) and stops before editing if an
  unrelated path is already changed. Pre-existing user work is never absorbed
  into a task commit; it must be preserved outside the execution worktree.
- Any Phase 0 item 1–12 failure, secret exposure, credential crossover,
  retained-buffer breach, migration rollback failure, or unexplained flaky
  concurrency result is a hard stop for the affected lane and triggers design
  re-review rather than a workaround.

## Planned package dependency graph

```text
credentials -> provider -> {httpserver, transition}
{canonical,codex,config,credentials} -> modelregistry
{provider,modelregistry,transition} -> gateway
{provider,modelregistry,transition} -> {surface,anthropictransport}
all packages -> cli composition root
```

No reverse edge is permitted. `credentials.Subscription` remains Codex-only;
Anthropic's `active-oauth` identity exists only in provider/meter types.

## Parallel execution boundaries

After Task 5 freezes contracts, concrete compile skeletons, and migration DDL,
the primary may dispatch these non-overlapping lanes in separate sibling Git
worktrees. Each lane produces one green commit; the primary reviews and
cherry-picks it into this worktree in dependency order:

- Lane A: `internal/httpserver` body/admission/listener plus tests.
- Lane B: `internal/modelregistry` plus catalogue/variant extraction tests.
- Lane C: `internal/anthropictransport` client, native catalogue/detail/count
  implementations, and exact transport fixtures only; the primary later
  applies the Codex metadata-cap integration.
- Primary lane: Task 6 migration 12 around the already-frozen DDL. Provider-
  aware meter work starts only after that commit is integrated and stays
  package-local until Task 15.

The primary integrates every lane before adapter, gateway, transition, or CLI
work continues. Agents may not share a worktree or edit
`internal/cli/cli.go`, `config.yaml`, `Makefile`, shared contract files,
migration DDL, or the same file concurrently.

Execution uses at most the three available background slots for Lanes A–C
while the primary runs Task 6. Invoke `superpowers:using-git-worktrees`, create
three clean sibling worktrees from the Task-5 commit on local branches
`agent/mp-http`, `agent/mp-registry`, and `agent/mp-anthropic`, and record each
absolute path before dispatch. Each agent runs only its focused and package
race tests, commits once, and reports the hash. The primary inspects
`git show --stat --oneline <hash>`, rejects any path outside the lane allowlist,
and cherry-picks in the order HTTP, registry, Anthropic after the primary
migration commit. Worktrees are removed only after their commit is integrated,
the main-worktree focused suites pass, and `git status --porcelain` is empty;
branches are retained until final completion for recovery.

---

## Task 0: Freeze the reviewed inputs and establish the baseline

**Files:**

- Modify: `docs/superpowers/specs/2026-09-18-multi-provider-claude-codex-gateway-design.md`
- Create: `docs/superpowers/plans/2026-09-18-multi-provider-claude-codex-gateway.md`
- Create: `docs/superpowers/reviews/2026-09-18-multi-provider-gateway-review.md`
- Modify: `docs/upstream/SHA256SUMS`
- Modify: `docs/upstream/OWNER-DECISIONS.md`
- Create: `internal/security/frozen_inputs_test.go`
- Create: `internal/security/stage_exact_test.go`
- Create: `scripts/stage-exact.sh`
- Verify only: every authoritative source plan named by `docs/upstream/SHA256SUMS`

**Step 1: Prove the reviewed spec and planning tree have not moved**

Run:

```sh
test "$(shasum -a 256 docs/superpowers/specs/2026-09-18-multi-provider-claude-codex-gateway-design.md | awk '{print $1}')" = "369455948996674254bb3d50f496f5579e1a6877fd03b88338543af88fb2e4c7"
git diff --check
mise exec -- go test ./...
```

Expected: exact hash match, no whitespace errors, and the existing suite green.
If the hash differs, stop and re-run the R1–R14 review before touching code.

**Step 2: Write a failing documentation-contract test**

Add focused tests under `internal/security` that require:

- one exact manifest row for the final spec, plan, review record, and every
  authoritative Phase 0–7/source-design input; recompute every digest rather
  than checking that a document merely mentions it;
- owner decisions naming no Enterprise live inference, read-only Pro auth,
  isolated ports, no global settings mutation, and the exact spec hash; and
- a closed staging helper whose task map exactly equals every **Files**
  allowlist, rejects injected/stale cached paths and directory arguments, and
  resolves Task 4 generated paths only through the verified digest grammar.

Run:

```sh
mise exec -- go test ./internal/security -run '^TestFrozenMultiProviderInputs$' -count=1
mise exec -- go test ./internal/security -run '^TestStageExactContract$' -count=1
```

Expected red: the new source-hash and owner-decision entries are absent.

**Step 3: Record, then verify, the immutable inputs**

Only after the plan review reaches its final zero-finding gate, update the
manifest and owner decisions without copying any auth file or secret. Record
the exact final plan/review hashes at that point; any subsequent edit requires
a new review pass and manifest refresh before implementation. Implement the
literal-path staging helper and run both focused tests again, then:

```sh
git diff --check
git status --short
```

Expected green: only the complete Task 0 allowlist is changed. Pre-existing
unrelated user changes remain untouched and must be moved to a separate
worktree or otherwise resolved by the owner before implementation; Task 0 may
not stage them.

**Step 4: Commit the planning checkpoint**

```sh
scripts/stage-exact.sh --task 0
git commit -m "docs: freeze multi-provider gateway design and plan"
```

Re-run `TestFrozenMultiProviderInputs` immediately before Tasks 4, 5, 18, and
19. A digest mismatch stops execution and requires targeted review plus a new
whole-plan P1–P14 pass before any later task resumes.

---

## Task 1: Implement the compatibility state and durable artifact engine

**Files:**

- Create: `internal/transition/compatibility/state.json`
- Create: `internal/transition/compatibility.go`
- Create: `internal/transition/compatibility_test.go`
- Create: `internal/transition/marker.go`
- Create: `internal/transition/marker_test.go`
- Create: `internal/transition/testdata/marker_golden.json`
- Create: `internal/phase0/legacy_compat.go`
- Create: `internal/phase0/legacy_compat_fs.go`
- Create: `internal/phase0/legacy_compat_test.go`
- Modify: `internal/phase0/command.go`
- Modify: `internal/phase0/command_test.go`

**Step 1: Create the compiling compatibility/marker API skeleton**

Declare only the closed state/policy types and the shared `cdxp1` mint/parse/
verify API with invalid/safe zero behavior. Add compile assertions. Do not add
successful parsing, cryptography, or filesystem behavior yet.

```sh
mise exec -- go test ./internal/transition -run '^TestCompatibilityAPIScaffold$' -count=1
```

Expected green: the new package compiles and exposes only the frozen surface.

**Step 2: Add red schema, cutoff, and marker tests**

Cover canonical `pending`, `epoch1`, and `legacy_disabled`; duplicate/unknown/
trailing fields; exact fixture and record schemas; filename/content digests;
sorted model IDs; fixed cutoff; exact build matching; pre-cutoff and post-cutoff
transition tables; stale artifacts; and ambiguous legacy-block policy. Marker
goldens cover exact domain/MAC bytes, route tag, nonce length, canonical
base64url, segment rejection, re-encoding equality, constant-time comparison,
and a fixture-only deterministic nonce source.

```sh
mise exec -- go test ./internal/transition -run 'Test(LegacyCompatibility|MarkerGolden)' -count=1
```

Expected red: the compiling skeleton returns its fixed not-implemented result
and fails the first canonical-state/marker golden assertion.

**Step 3: Implement the read-only embedded policy and shared marker codec**

Use `//go:embed compatibility/*`. Expose only validated runtime policy and
closed classifications, not raw files. Keep the checked-in state exactly
`pending`; normal multi-provider startup will later fail closed on it. The same
marker implementation and golden file are mandatory dependencies for Phase 0
mint/round-trip, unpinned Codex output, continuity lookup, and restart cleanup;
no lane may add another marker parser.

Re-run the focused transition tests until green.

**Step 4: Add red publication and recovery tests**

Inject failures before/after every write, fsync, hard link, unlink, manifest
rename, and directory fsync. Cover matching and mismatched pre-manifest
`EEXIST`, post-manifest cleanup, no-follow regular-file checks, dirty
destination, expected-state digest, partial staging, idempotent rerun, reprobe,
disable, and pending-to-disabled cutoff behavior. Add a synthetic approval
commit fixture and cover exact fixture/record/state digest binding, wrong or
unrelated commit, same-path valid-stage substitution, directory-entry TOCTOU,
recovery rerun substitution, old-state retry versus approved-target completion,
and exact pre-install rollback inventory.

```sh
mise exec -- go test ./internal/phase0 -run '^TestLegacyCompat' -count=1
```

Expected red: command dispatch reaches the explicit not-implemented publisher
and fails the first publication assertion; it must compile.

**Step 5: Implement stage/install/reprobe/disable/verify/evidence/discard**

Use destination-local `0600` `O_EXCL|O_NOFOLLOW` temporaries, fsync/revalidate,
no-replace hard-link publication for content-addressed files, manifest-last
same-directory rename, directory fsyncs, and the exact recovery grammar. Reuse
the repository-local lock pattern, not a process-only mutex.

Add a closed `legacy-compat-evidence-append|rollback-append` lifecycle. Append
accepts only a fully verified, approval-bound stage whose exact target is
installed. It emits only the approved boolean/build/model-ID/digest fields,
stores the destination's verified prior length and SHA-256 in the stage, and
publishes exactly prior bytes plus the canonical record through a
destination-local `0600` no-follow/O_EXCL temporary, file fsync, atomic rename,
and parent fsync. It never reads provider text or the auth source. Retry is
idempotent only for the exact prior-prefix-plus-record bytes. `rollback-append`
is available only before the evidence commit and only when the destination is
exactly that recorded prefix plus record; it restores the prefix through the
same atomic protocol. Fault tests cover every write/fsync/rename boundary and
prove no duplicate, short, or partial record is observable.

Add `legacy-compat-stage-discard --stage <path>` for pre-install abandonment
and `legacy-compat-stage-finalize --stage <path> --installed-state-sha256
<digest>` for post-commit cleanup. They accept only an absolute
`/private/tmp/codex-proxy-phase0.<six-safe-chars>` directory
created by the current controller, opens and validates it without following
symlinks, requires mode `0700`, rejects hard-linked/non-regular/unknown entries,
and removes only the closed stage grammar. It refuses a stage whose install
phase marker exists unless `legacy-compat-install-rollback` has restored and
verified the exact pre-install destination inventory recorded before the first
mutation. That rollback atomically restores the prior state manifest last,
removes only verified newly installed content-addressed files absent from the
prior inventory, fsyncs the destination, and is crash-idempotent. The finalize
variant requires a complete staged record, a matching verified installed state
digest, the approval commit passed by `--approval-commit`, and the successful
evidence commit passed by `--evidence-commit`; it
resolves the commit and parent, proves the parent tree contains the exact prior
compatibility inventory and evidence-document prefix, and proves the commit
tree changes exactly the approved installed artifacts plus the canonical
record. Wrong, unrelated, or extra-path commits are rejected. Once installation
begins, failure recovery retains and re-verifies that stage until installation
converges to the approved target, or append is rolled back, installation is
rolled back, and the verified stage is abandoned. Tests inject faults across
all three recovery operations.

**Step 6: Verify and commit**

```sh
mise exec -- go test -race ./internal/transition ./internal/phase0 -count=1
git diff --check
scripts/stage-exact.sh --task 1
git commit -m "feat: add legacy compatibility artifact lifecycle"
```

---

## Task 2: Install pre-secret process privacy and strict probe configuration

**Files:**

- Create: `internal/security/bootstrap_unix.go`
- Create: `internal/security/bootstrap_test.go`
- Create: `internal/security/signals_unix.go`
- Create: `internal/security/signals_test.go`
- Create: `internal/security/debug_surface_test.go`
- Modify: `cmd/codex-proxy/main.go`
- Modify: `cmd/phase0-capture/main.go`
- Modify: `internal/config/config.go`
- Create: `internal/config/multiprovider.go`
- Create: `internal/config/multiprovider_test.go`
- Create: `internal/config/memory.go`
- Create: `internal/config/memory_test.go`
- Modify: `internal/config/config_test.go`
- Modify: `config.yaml`

**Step 1: Add red privacy subprocess tests**

Cover exact `GOTRACEBACK=none` one-time re-exec, bad/repeated marker, exec
failure, `debug.SetTraceback("none")`, verified `RLIMIT_CORE=0`, intercepted
SIGQUIT, unrecovered panic, runtime fatal/deadlock marker, fixed output only,
and absence of a core file or stack. `TestNoDebugSurface` scans the ordinary
production import graph and registered routes and rejects `net/http/pprof`,
`runtime/pprof`, `runtime/trace`, profile/trace/dump registration, the default
debug mux, and every `/debug`, pprof, stack, heap, goroutine, profile, trace, or
dump endpoint. Test-only imports behind `_test.go` remain allowed.

```sh
mise exec -- go test ./internal/security ./cmd/codex-proxy -run 'Test(Traceback|Core|SIGQUIT|MainBootstrap|CrashPrivacy|NoDebugSurface)' -count=1
```

Expected red: bootstrap is absent and current `os.Exit` bypasses deferred signal
cleanup.

**Step 2: Implement bootstrap before config, secrets, and goroutines**

Refactor main to compute an exit code, explicitly stop signal handling after
sensitive goroutines exit, then call `os.Exit`. Apply the same shared bootstrap
as the first action of `phase0-capture`, because it reads the authorized auth
source during the live gate. Emit only fixed failure codes.

**Step 3: Add red strict-config and memory-envelope tests**

First declare the new config structs/fields and a checked-calculation API that
compile but return a fixed invalid/not-implemented result. Then cover every
spec default and maximum, 8 MiB YAML cap, fixed Anthropic origin,
identifier/list limits, duration and cross-field rules, environment override
revalidation, checked arithmetic, exact default `534749184` bytes, exact
512 MiB acceptance, and one-byte-over rejection.

```sh
mise exec -- go test ./internal/config -run 'Test(MultiProvider|Retained|ConfigurationFile|Environment)' -count=1
```

Expected red: the compiling config scaffold returns its fixed invalid result
and the first exact-default/envelope assertion fails.

**Step 4: Implement strict config without weakening old validation**

Preserve `KnownFields(true)` and existing Codex settings. Treat programmatic
zero-value test fixtures explicitly; do not silently turn invalid production
zeroes into unlimited values.

**Step 5: Verify and commit**

```sh
mise exec -- go test ./internal/security ./cmd/codex-proxy ./cmd/phase0-capture \
  -run 'Test(Traceback|Core|SIGQUIT|MainBootstrap|CrashPrivacy|NoDebugSurface)' -count=1
mise exec -- go test -race ./internal/security ./internal/config -count=1
mise exec -- go test ./cmd/codex-proxy ./cmd/phase0-capture -count=1
git diff --check
scripts/stage-exact.sh --task 2
git commit -m "feat: enforce gateway privacy and resource configuration"
```

---

## Task 3: Build the guarded Phase 0 probe controller and probe-only server

This task may implement only the narrow pending-state bootstrap needed to
observe Claude Code. It must not enable ordinary multi-provider serving or
install an artifact. Production contracts and adapters remain Tasks 5–13.

**Files:**

- Create: `internal/cli/serve_flags.go`
- Create: `internal/cli/serve_flags_test.go`
- Create: `internal/cli/startup_id.go`
- Create: `internal/cli/startup_id_test.go`
- Create: `internal/phase0/probe_run.go`
- Create: `internal/phase0/probe_run_test.go`
- Create: `internal/phase0/probe_process.go`
- Create: `internal/phase0/probe_process_test.go`
- Create: `internal/phase0/probe_gateway.go`
- Create: `internal/phase0/probe_gateway_test.go`
- Create: `internal/phase0/scenario_driver.go`
- Create: `internal/phase0/scenario_driver_test.go`
- Create: `internal/phase0/scenario_pty_unix.go`
- Create: `internal/phase0/scenario_pty_unix_test.go`
- Create: `internal/phase0/secret_env.go`
- Create: `internal/phase0/secret_env_test.go`
- Create: `internal/claudecli/command.go`
- Create: `internal/claudecli/command_test.go`
- Create: `internal/claudecli/testdata/help-2.1.273.txt`
- Create: `scripts/run-phase0.sh`
- Create: `docs/superpowers/reviews/2026-09-18-phase0-prelive-review.md`
- Create: `internal/security/scanner.go`
- Create: `internal/security/scanner_test.go`
- Create: `internal/security/secret_scan_test.go`
- Create: `cmd/secret-scan/main.go`
- Create: `cmd/secret-scan/main_test.go`
- Create: `scripts/run-secret-scan.sh`
- Modify: `internal/phase0/auth.go`
- Modify: `internal/phase0/auth_test.go`
- Modify: `internal/phase0/command.go`
- Modify: `internal/phase0/command_test.go`
- Modify: `internal/cli/cli.go`
- Modify: `internal/cli/cli_test.go`
- Modify: `internal/cli/port_test.go`
- Modify: `internal/cli/task4_test.go`
- Modify: `internal/oauth/refresh.go`
- Modify: `internal/oauth/refresh_test.go`
- Modify: `internal/codex/transport.go`
- Modify: `internal/codex/transport_test.go`
- Modify: `internal/clientkeys/service.go`
- Modify: `internal/clientkeys/service_test.go`

**Step 1: Add red guard tests**

First add compiling flag/controller/executor stubs whose only result is the
fixed unsupported error. Then prove `pending` rejects normal serve and every
non-probe management operation;
probe mode requires controller marker, fresh `0700` directories, loopback
non-10001 bind, production Anthropic origin, startup-ID file inside the data
directory, no Enterprise configuration, no bare overflow, no global-setting
write, no refresh, and an OAuth-preserving plain interactive Claude command.
Reject `--bare`, API-key/auth-token environment overrides, and broad permission
bypass. The shared `internal/claudecli` validator accepts any installed build
(amendment S116: no version or help-text pin, since Claude Code self-updates
every day or two), requires `--version` to be exactly `X.Y.Z (Claude Code)`
and `--help` to still offer `--setting-sources`, `--strict-mcp-config`, and
`--permission-mode` with `"manual"`, accepts only plain interactive `claude`
for this workflow, and fails closed before any live child is launched. Validate Pro JWT `exp` locally and require at least 20
minutes without retaining token bytes.

```sh
mise exec -- go test ./internal/phase0 ./internal/cli ./internal/oauth ./internal/codex \
  -run 'Test(ProbeRun|Phase0Probe|AcceptanceNoRefresh|StartupID|TokenLifetime)' -count=1
```

Expected red: the guard reaches the compiling stub's fixed unsupported result
instead of satisfying the first probe-mode assertion.

**Step 2: Add the complete hermetic Phase 0 matrix before the server**

Use scripted fake Claude children and fake fixed-origin providers to cover each
item 1–12 individually: discovery attempt; canonical/stable/distinct session
IDs; sentinel retry/tool/cache-control/compaction anchoring; catalogue/detail/
pagination; simultaneous and multi-value headers; native SSE/pings/unknown/
usage; count; cancellation/error bytes; thinking classifications and Pro
signature; extended-thinking tool/restart/suspension; shared fixture `cdxp1`
round-trip; and restart cleanup with visible/tool continuity. For each item,
flip exactly one classification and prove no stage is emitted.

```sh
mise exec -- go test ./internal/phase0 -run 'Test(ProbeGatewayItems1To12|ProbeRunAggregation)' -count=1
```

Expected red: the compiling probe stubs return a fixed unsupported result and
the first item-1 assertion fails; no paid/live code runs.

**Step 3: Refactor refresh behind an executor interface**

Keep normal Codex behavior unchanged. Add a fail-closed no-refresh executor for
probe/acceptance. Test one 401 never refreshes or retries in that mode.

**Step 4: Implement the probe-only server**

Reuse existing bounded phase0 capture/redaction and Codex surface behavior.
The native half uses a fixed-origin, no-proxy, no-redirect, no-cookie,
no-auto-decompression client and emits only the closed Phase 0
classifications. The synthetic marker cases use fixture-only values. No probe
body, OAuth value, real signature, account identifier, or model response text
is persisted. It imports and uses Task 1's marker codec and golden vector.

**Step 5: Implement the cross-mode controller and secret launcher**

Run the same child command sequentially with only the nonsecret
`CODEX_PROXY_PHASE0_MODE=native|pro` distinction. Its closed environment sets
only the fresh `ANTHROPIC_BASE_URL`, one
`ANTHROPIC_CUSTOM_HEADERS=X-Codex-Proxy-Key: <owned-secret>` value, and
`CLAUDE_CODE_ENABLE_GATEWAY_MODEL_DISCOVERY=1` in addition to a minimal
inherited process environment; it removes `ANTHROPIC_API_KEY`,
`ANTHROPIC_AUTH_TOKEN`, and any pre-existing base/custom-header override.
Preserve the existing
`Issue`/`Issued.Plaintext` string API for all current non-live callers; add a
separate `IssueSecret` API returning an owned destroyable byte buffer and use it
only in Phase 0 and the new isolated acceptance harness. Pass that buffer over
an anonymous inherited pipe to a tiny same-binary launcher process; only that
short-lived process constructs the Claude environment, then `exec`s Claude.
The `cdx_` value therefore remains in Claude's command-scoped process
environment until Claude exits, as explicitly acknowledged by the execution
rules. The controller never materializes that new secret as a Go string,
overwrites its own buffer after pipe transfer, closes every pipe end on
success/error/cancel, and stops both servers before staging. Add destructive
buffer tests and unchanged-behavior tests for every legacy `Issue` caller.

**Step 6: Prove failure atomicity, cleanup, and stage secrecy**

Test child timeout/cancel/crash, wrong startup ID, stale listener/file, partial
stage, invalid classifications, secret canaries, source-auth before/after
digest/mode equality, and zero surviving child processes/data directories.
The bootstrapped Phase 0 controller retains bounded child output only in owned
memory, invokes the production `internal/security.Scanner` directly before any
stage record is emitted, and carries forward only a closed scan
classification. On success it zeroes the output buffers and removes both
temporary data directories before capture returns. On detection, scan error,
panic, cancellation, or crash it emits only a fixed failure, zeroes/deletes the
same raw material, and makes the stage noninstallable before discarding it.
Positive-detection and kill/restart tests prove that no raw output or data-tree
bytes remain after capture returns. Shell-fixture tests interrupt
`scripts/run-phase0.sh` before and after the fsynced install-started marker and
prove `set -euo pipefail`, immediate trap installation, child reap before
discard, pre-install removal, post-install retention, variable cleanup, and
idempotent classification of the old retry/rollback checkpoint versus the
approved complete target; only the latter satisfies installation completion.

Because Go's testing runner independently recovers test panics and prints
`debug.Stack`, no ordinary `go test` process may read a live stage. Move the
bounded scanner into production `internal/security.Scanner` and expose exactly:

```text
secret-scan scan --repo <canonical-root> [--stage <canonical-stage>] [--compat <canonical-dir>]
```

`cmd/secret-scan` calls the shared pre-secret bootstrap as the first statement
of `main`, wraps the scanner in its own fixed top-level recover, emits only
closed result codes, and tears down signals only after every scanned buffer is
zeroed and FD closed. It accepts no secret-bearing environment input. Static
tests reject sensitive package initialization. `TestSecretScannerCrashPrivacy`
runs the exact built command with canary-bearing repo/stage fixtures through
re-exec failure, panic, runtime fatal, SIGQUIT, and core paths and proves no
stack, core, or raw canary bytes.

`scripts/run-secret-scan.sh` builds the command into a new `0700` temp directory
before accepting any live-stage path, verifies owner/mode/type/link count and
binary digest, executes it directly with `GOTRACEBACK=none`, and removes it only
after exit. For live work, `run-phase0.sh capture` and
`run-live-acceptance.sh capture` perform that build before auth/stage creation,
retain the verified executable stage in their closed controller state, and
provide a `secret-scan` subcommand that can only execute that prebuilt binary.
Their discard/finalize paths remove the executable stage after the last scan.
No `go test`, `go run`, `go build`, `mise`, or testing framework may sit in a
live scanner execution path.

`run-phase0.sh secret-scan` accepts only canonical absolute stage/repo and
optional compatibility paths, reopens/revalidates the stage and executable,
and rejects `/tmp`, `/var`, relative, or otherwise nonphysical inputs rather
than normalizing them. By this point raw child output and temporary data trees
no longer exist; only the controller's closed classification may appear in the
stage. Any external scan failure retains only the sanitized stage and scanner
for recovery. Review rejection, verified pre-install abandonment, installation
rollback/abandonment, and finalization delete the scanner only after their last
successful scan. Shell-contract tests cover alias/omission/substitution,
relative paths, inode/path replacement, scan failure, and every cleanup
boundary. Darwin fixtures prove every returned scanner argument is physical,
stage substitution is rejected, and discard/rollback/finalize recover in a
later shell.

**Step 7: Verify and commit**

```sh
mise exec -- go test -race ./internal/phase0 ./internal/cli ./internal/oauth ./internal/codex ./internal/clientkeys ./internal/security -count=1
mise exec -- go test ./internal/security ./cmd/secret-scan \
  -run 'Test(SecretScan|SecretScannerCrashPrivacy|NoSensitiveScannerInit)' -count=20
mise exec -- go test ./... -count=1
git diff --check
scripts/stage-exact.sh --task 3
git commit -m "feat: add guarded multi-provider phase zero probe"
```

**Step 8: Independent pre-live security gate**

Before Task 4, dispatch an independent protocol/security review of the exact
Task 3 commit and literal Task 4 wrapper. It must inspect the launcher,
command-scoped environment construction, installed-help validator, auth-file
handling, child/process-group cleanup, artifact publisher/discarder, stage
recovery, the prebuilt direct secret-scanner entrypoint/crash subprocesses, and
no-refresh behavior. Record zero Blocker/Major/actionable Minor
findings first in the reviewer's out-of-band result; the reviewer does not edit
the worktree. Task 3R alone appends that result to the separate Phase 0
execution-review file, and the frozen design/plan review record is never
mutated. Any code or command amendment requires the full Task 3 test set, a
scoped fix commit, and a fresh zero-finding review before the live probe.

---

## Task 3R: Commit the independent pre-live review checkpoint

**Files:**

- Modify append-only: `docs/superpowers/reviews/2026-09-18-phase0-prelive-review.md`
- Create append-only: `docs/superpowers/reviews/2026-09-18-phase0-approvals.jsonl`

After the Step-8 reviewer returns zero findings, append only its sanitized
commit hash, rubric, reviewer identity, and zero-finding result. If review
requires code changes, do not create this checkpoint: add the Task-3-owned red
reproducer, use the `fix-3` staging map for a scoped fix commit, rerun all Task 3
tests, and repeat the independent review.

```sh
scripts/stage-exact.sh --task 3-review
git commit -m "review: approve guarded phase zero probe"
test -z "$(git status --porcelain)"
```

Task 4 may not begin without this clean, recoverable review commit.

---

## Task 4: Execute and freeze the live Phase 0 compatibility gate

**Files produced only after a successful reviewed run:**

- Create: `internal/transition/compatibility/fixture-<sha256>.json`
- Create: `internal/transition/compatibility/record-<sha256>.json`
- Modify: `internal/transition/compatibility/state.json`
- Modify append-only: `docs/PHASE0-GO-NO-GO.md`
- Modify append-only: `docs/superpowers/reviews/2026-09-18-phase0-prelive-review.md`
- Modify append-only: `docs/superpowers/reviews/2026-09-18-phase0-approvals.jsonl`

**Step 1: Preflight without inference**

Re-run the frozen-input test, then use the reviewed `set -euo pipefail`
wrapper. The Pro path is a non-exported shell variable. No shell utility opens
or hashes the auth file: the already-hardened controller opens it read-only
with no-follow checks, records device/inode/mode/size/digest in locked process
memory, validates JWT lifetime, and returns only closed `unchanged`/`changed`
classifications after all children and servers stop.

`scripts/run-phase0.sh capture` validates a clean compatibility destination,
free loopback port other than 10001, creates its own fresh empty `0700` stage,
no Enterprise
variable/path, no normal server on the chosen port, and installed Claude CLI
semantics. Inside the wrapper, `set -euo pipefail` is the first statement and
the EXIT/INT/TERM/HUP trap is installed immediately after its internal
`mktemp`; on success stdout contains only the validated absolute stage path.
On any pre-install failure the trap first terminates and reaps the controller's
entire process group, asks the hardened controller to prove the source auth is
unchanged, then invokes the closed Task 1 stage-discard command and clears its
shell variables. A successful capture writes/fsyncs a closed `review_pending`
marker and deliberately retains the stage for Step 3.

Use exactly:

```sh
mise exec -- go test ./internal/security -run '^TestFrozenMultiProviderInputs$' -count=1
mise exec -- go test ./internal/phase0 ./internal/security -run 'Test(Phase0LivePreflight|SecretScan)' -count=1
gateway_auth_file=/Users/ppatel/.codex/auth.json
gateway_stage_dir="$(scripts/run-phase0.sh capture \
  --listen 127.0.0.1:11001 \
  --timeout 30m \
  --pro-auth-file "$gateway_auth_file" \
  -- claude)"
```

The named `internal/phase0/scenario_driver.go` runs the supplied Claude command
inside a bounded Unix PTY so it can issue the real `/model` command, ordinary
turns, retries, compaction, and one explicitly approved synthetic tool action.
It classifies protocol evidence at the proxy boundary rather than persisting
terminal text; the child launcher constructs its command-scoped environment.
The controller must prove all Phase 0 items 1–12.

Expected: deterministic fixture/record/state in the disposable stage and no
credential/body/signature content. Any failure stops Tasks 5–19 and returns to
design review.

**Step 2: Independently review the closed stage before installation**

Run the exact verifier and stage-aware secret scan, then dispatch a separate
read-only protocol/security reviewer against the Task 3 commit, closed staged
fixture/record/state diff, and verifier output. The reviewer may inspect only
closed booleans, build identity, model IDs, sizes, digests, and schemas—never
the auth source or terminal/provider content. Installation is forbidden until
that pass records zero Blocker/Major/actionable Minor findings in the review
file created in Task 3. On reviewer rejection, append the sanitized rejection
to that file, commit it through the exact `4-review-reject` map, discard the
stage, and return to Task 3; no rejected live-review evidence remains dirty.

```sh
mise exec -- go run ./cmd/phase0-capture legacy-compat --verify --stage "$gateway_stage_dir"
scripts/run-phase0.sh secret-scan \
  --stage "$gateway_stage_dir" --repo "$gateway_repo_root"
```

On approval, append only the sanitized reviewer identity, Task-3 commit, stage
fixture/record/state digests, rubric, and zero-finding result, then create the
recoverable pre-install checkpoint before any destination mutation:

```sh
scripts/stage-exact.sh --task 4-review-approve
git commit -m "review: approve phase zero compatibility stage"
gateway_phase0_approval_commit="$(git rev-parse HEAD)"
test -z "$(git status --porcelain)"
```

An interruption or voluntary stop after this approval but before installation
can now discard the external stage and return to this clean approval commit;
stage/recovery tests exercise that exact boundary. On a later shell, resolve
the same clean approval commit into `gateway_phase0_approval_commit` before
install; a different HEAD is rejected.

Reviewer rejection uses exactly:

```sh
scripts/stage-exact.sh --task 4-review-reject
git commit -m "review: reject phase zero compatibility stage"
mise exec -- go run ./cmd/phase0-capture legacy-compat-stage-discard \
  --stage "$gateway_stage_dir"
unset gateway_auth_file gateway_stage_dir
test -z "$(git status --porcelain)"
```

Voluntary abandonment before review or any other pre-install stop has no
review finding to record and must not fabricate one. It uses exactly:

```sh
mise exec -- go run ./cmd/phase0-capture legacy-compat-stage-discard \
  --stage "$gateway_stage_dir"
unset gateway_auth_file gateway_stage_dir gateway_phase0_approval_commit
test -z "$(git status --porcelain)"
```

**Step 3: Install, append evidence, scan, and commit atomically**

`scripts/run-phase0.sh install` writes and fsyncs the install-started marker
before the first destination mutation. Its trap never deletes such a stage.
On interruption or installer failure, retain the stage and rerun the same
install command. The old state is only a safe retry/rollback checkpoint and
can never satisfy installation completion. Before a successful return, the
installer must hold the repository/stage locks, resolve the supplied approval
commit, parse its sanitized approval record, and verify the stage's exact
fixture, record, and target-state digests against that commit immediately
before the first mutation. It keeps the stage directory open by verified FD and
revalidates inode/bytes at each publication boundary; valid-stage substitution,
path replacement, approval-record substitution, and recovery-rerun TOCTOU all
fail closed. Completion requires the installed state digest to equal the
approved staged target and both referenced content-addressed artifacts to
verify fully. No evidence append or Task 5 may proceed merely because the old
state is intact. After exact target convergence, append only the controller's closed evidence to
`docs/PHASE0-GO-NO-GO.md`, then scan the repository, installed artifacts, and
retained stage after that append. Rebuild because embedded files do not change
a running binary.

```sh
gateway_state_sha="$(shasum -a 256 internal/transition/compatibility/state.json | awk '{print $1}')"
scripts/run-phase0.sh install \
  --stage "$gateway_stage_dir" \
  --dest internal/transition/compatibility \
  --approval-commit "$gateway_phase0_approval_commit" \
  --expect-state-sha256 "$gateway_state_sha"
mise exec -- go run ./cmd/phase0-capture legacy-compat --verify \
  --dest internal/transition/compatibility \
  --approval-commit "$gateway_phase0_approval_commit" \
  --require-installed-target
mise exec -- go run ./cmd/phase0-capture legacy-compat-evidence-append \
  --stage "$gateway_stage_dir" \
  --approval-commit "$gateway_phase0_approval_commit" \
  --dest docs/PHASE0-GO-NO-GO.md
scripts/run-phase0.sh secret-scan \
  --stage "$gateway_stage_dir" \
  --repo "$gateway_repo_root" \
  --compat "$gateway_repo_root/internal/transition/compatibility"
```

**Step 4: Re-verify, commit, and finalize the stage**

```sh
mise exec -- go test ./internal/transition ./internal/phase0 -count=1
git diff --check
git status --short
```

Require the controller's closed source-auth identity result to be `unchanged`
and prove no child/process group remains. Commit only the closed compatibility
artifacts and redacted evidence:

```sh
scripts/stage-exact.sh --task 4
git commit -m "test: freeze multi-provider compatibility evidence"
```

Only after the successful commit, finalize the controller-created stage using
the installed state digest and evidence commit. The command revalidates the
prefix, ownership/mode, complete record, installed digest, and commit before
removal; it zeroes controller buffers and clears shell variables.

```sh
gateway_installed_sha="$(shasum -a 256 internal/transition/compatibility/state.json | awk '{print $1}')"
gateway_evidence_commit="$(git rev-parse HEAD)"
mise exec -- go run ./cmd/phase0-capture legacy-compat-stage-finalize \
  --stage "$gateway_stage_dir" \
  --installed-state-sha256 "$gateway_installed_sha" \
  --approval-commit "$gateway_phase0_approval_commit" \
  --evidence-commit "$gateway_evidence_commit"
unset gateway_auth_file gateway_stage_dir gateway_state_sha gateway_phase0_approval_commit gateway_installed_sha gateway_evidence_commit
```

If any command after evidence append and before the Task-4 evidence commit
fails, do not leave a partial audit record or installed-but-uncommitted policy.
Run exactly:

```sh
scripts/stage-exact.sh --unstage-task 4
mise exec -- go run ./cmd/phase0-capture legacy-compat-evidence-rollback-append \
  --stage "$gateway_stage_dir" \
  --dest docs/PHASE0-GO-NO-GO.md
mise exec -- go run ./cmd/phase0-capture legacy-compat-install-rollback \
  --stage "$gateway_stage_dir" \
  --dest internal/transition/compatibility \
  --approval-commit "$gateway_phase0_approval_commit"
mise exec -- go run ./cmd/phase0-capture legacy-compat --verify-preinstall \
  --stage "$gateway_stage_dir" \
  --dest internal/transition/compatibility
mise exec -- go run ./cmd/phase0-capture legacy-compat-stage-discard \
  --stage "$gateway_stage_dir"
unset gateway_auth_file gateway_stage_dir gateway_state_sha gateway_phase0_approval_commit gateway_installed_sha gateway_evidence_commit
git diff --check
test -z "$(git status --porcelain)"
```

Each operation is idempotent, fsync-backed, and refuses unrelated bytes.
Crash/fault tests execute that literal recovery sequence at every append, scan,
staging, and commit boundary. After the evidence commit succeeds, rollback is
forbidden and only the commit-tree-verifying finalizer may remove the stage.

---

## Task 5: Freeze shared contracts and import boundaries

**Files:**

- Create: `internal/provider/types.go`
- Create: `internal/provider/types_test.go`
- Create: `internal/contracts/contracts_external_test.go`
- Create: `internal/transition/contracts.go`
- Create: `internal/transition/coordinator.go` (compiling concrete skeleton)
- Create: `internal/transition/stateless.go` (compiling concrete skeleton)
- Create: `internal/gateway/contracts.go`
- Create: `internal/gateway/contracts_test.go`
- Create: `internal/httpserver/body.go` (compiling concrete skeleton)
- Create: `internal/modelregistry/registry.go` (compiling concrete skeleton)
- Create: `internal/anthropictransport/adapter.go` (compiling concrete skeleton)
- Create: `internal/anthropictransport/catalog.go` (compiling concrete skeleton)
- Create: `internal/anthropictransport/count.go` (compiling concrete skeleton)
- Create: `internal/anthropictransport/summary.go` (compiling concrete skeleton)
- Create: `internal/surface/adapter.go` (compiling concrete skeleton)
- Create: `internal/surface/count.go` (compiling concrete skeleton)
- Create: `internal/surface/summary.go` (compiling concrete skeleton)
- Create: `internal/store/migrate_v12.go` (exact primary-owned DDL/constants only)
- Create: `internal/store/migrate_v12_contract_test.go`

**Step 1: Declare compiling shared interfaces and safe concrete skeletons**

Add exact method sets and minimal concrete constructors whose only runtime
result is a typed fixed `not_implemented` error or invalid empty snapshot. They
must not dispatch, persist, allocate request-sized buffers, or start goroutines.
Freeze migration-12 DDL/check/index constants in the primary-owned store file.

In `internal/gateway/contracts.go`, freeze three provider-neutral operation
contracts in addition to inference `Adapter`: `NativeDiscovery` returns one
bounded owned catalogue result with explicit `Release`; `NativeModelDetail`
relays one native detail response without model reinterpretation; and
`ProviderCounter` consumes the already-projected `BodyView`, selected target,
and optional Codex selection without accepting any transition observer. Define
their exact result/outcome enums, response-commit ownership, cancellation,
capacity-acquisition result, and release ordering. Discovery owns only its
dedicated capacity/buffers; native detail and count acquire exactly one native
provider slot, while Codex count uses its existing Codex route capacity. The
gateway always releases `CountProjection` after the provider call; no count
contract can initialize or mutate session state, call `Finished`, generate a
summary, or retain request/header/body/selection views.

Freeze `transition.StatelessProjector` and its `StatelessProjection` result.
The projector consumes a borrowed outer `BodyView`, target provider, and frozen
legacy policy without accepting a store/coordinator/session. With no committed
source binding it never performs broad boundary-thinking removal or the epoch
legacy heuristic. For an Anthropic target it removes only thinking carrying a
cryptographically verified `cdxp1` marker, preserves every unverified native
opaque/redacted thinking byte-for-byte, and returns the fixed 409 for any
ambiguous legacy block. For a Codex target it leaves the body byte-identical
apart from the same ambiguity rejection; the existing Codex adapter alone
applies its no-continuity translation policy. The result always has `Body()` and exactly-once
`Release()`: an unchanged projection may borrow the outer view with a no-op
release, while a changed projection owns one bounded clone that release zeroes.
Neither form may outlive the outer handler body. Coordinator
`PrepareInference` and `ProjectForCount` remain the sole gateway entry points;
their absent-session branches use this projector and return a stateless commit
observer/prepared request or count projection with no store access.

**Step 2: Write compile-contract, enum, DDL, and DAG tests**

Assert the exact spec interfaces, invalid zero values, every `Valid` method,
non-retention contracts, and real `var _ Interface = (*Concrete)(nil)` checks
for the body, registry/snapshot, both adapters, both summary generators, and
coordinator/stateless projector. Add concrete assertions for Anthropic discovery/detail/count and
Codex count implementations, including their owned-result/release and capacity
interfaces. Assert exact migration DDL bytes and add an import-DAG test that
rejects forbidden package edges.

```sh
mise exec -- go test ./internal/provider ./internal/contracts ./internal/transition ./internal/gateway ./internal/store \
  -run 'Test(Contracts|Enum|ImportDAG|Migration12Contract)' -count=1
```

Expected red: the first invalid-zero/DDL/import-edge assertion fails while all
new packages and exact concrete-interface assertions compile.

**Step 3: Implement leaf validation and freeze the synchronization point**

Do not add runtime logic, globals, or cross-lane concrete imports. Document
ownership on `BodyView`, snapshot/view, header view, prepared request,
projection, commit callbacks, and result buffers.

**Step 4: Verify and commit**

```sh
mise exec -- go test ./internal/provider ./internal/contracts ./internal/transition ./internal/gateway ./internal/store -count=1
git diff --check
mise exec -- go test ./internal/security -run '^TestFrozenMultiProviderInputs$' -count=1
scripts/stage-exact.sh --task 5
git commit -m "feat: freeze multi-provider gateway contracts"
```

This commit is the synchronization point before parallel implementation lanes.

---

## Task 6: Apply migration 12 atomically

**Files:**

- Modify: `internal/store/store.go`
- Modify: `internal/store/migrate.go`
- Modify: `internal/store/migrate_v12.go`
- Create: `internal/store/migrate_v12_test.go`
- Modify: `internal/store/store_test.go`

**Step 1: Add red migration fixtures for versions 1–11**

Cover exact table/index/check schemas, valid row preservation, invalid-row
closed counts, SQLite storage-class digest framing, NULL/type/delimiter/order
collisions, two starters, a barriered concurrent writer, and injected failure
at every preflight/copy/digest/swap/check/ledger/commit phase.

```sh
mise exec -- go test ./internal/store -run '^TestMigration12' -count=1
```

Expected red: migration 12 is absent and current startup applies pending
migrations separately.

**Step 2: Implement the explicit two-phase open and one locked transaction**

For an existing v1–11 database, first open a read-only/query-only connection
with no write-capable PRAGMA, run version-specific preflight, and close it.
Only after a clean preflight may startup open the normal WAL DSN, obtain one
dedicated connection, issue `BEGIN IMMEDIATE`, recheck ledger/projection, apply
every pending migration through 12, compare framed digests/counts, swap,
recreate indexes, run checks, record ledger, and commit. Errors expose only
table/constraint/count. Fresh databases use the normal creation path but still
apply their entire migration chain in one locked transaction.

**Step 3: Run concurrency and rollback evidence**

```sh
mise exec -- go test -race ./internal/store -run '^TestMigration12Concurrent' -count=20
mise exec -- go test ./internal/store -run '^TestMigration12' -count=1
```

Preflight rejection must leave the primary database file and any pre-existing
durable WAL bytes unchanged. SQLite may create, resize, or remove the ephemeral
SHM coordination file even through a correct read-only/query-only open, so SHM
byte/lifecycle identity is explicitly not asserted. Faults after `BEGIN
IMMEDIATE` must restore logical table/index schemas, migration ledger, row
counts, and the framed storage-class digest; WAL/SHM byte identity is not
asserted because SQLite may legitimately normalize them.

**Step 4: Commit**

```sh
scripts/stage-exact.sh --task 6
# The helper also proves the frozen Task 5 DDL constants did not change.
git commit -m "feat: add atomic provider-aware schema migration"
```

---

## Task 7: Make meter and diagnostic packages provider-aware and private

**Files:**

- Create: `internal/meter/types.go`
- Modify: `internal/meter/record.go`
- Create: `internal/meter/summary.go`
- Modify: `internal/meter/record_test.go`
- Modify: `internal/diagnostics/diagnostics.go`
- Modify: `internal/diagnostics/diagnostics_test.go`
- Modify: `internal/diagnostics/sentry_test.go`

**Step 1: Add red provider/route/kind persistence tests**

First declare compiling validated meter/diagnostic types and query APIs with
fixed invalid/not-implemented results. Then cover the exact OpenAI/Anthropic
matrix, nullable pre-route logs, handoff parent
rules, source-provider attribution, deterministic summary row order/data,
group-level cache ratio, zero/no-row observer behavior, and bounded pruning.

```sh
mise exec -- go test ./internal/meter -run 'Test(ProviderAware|Handoff|UsageSummary|Retention)' -count=1
```

Expected red: schema-backed types and queries are Codex-only.

**Step 2: Implement meter-owned validated types and queries**

Do not add `active-oauth` to credentials/router enums. Preserve existing rows,
retention, checked counters, and exact CLI column order.

**Step 3: Add red diagnostic/Sentry tests**

Prove every closed provider, route, transition direction, handoff outcome and
failure, upstream request ID grammar, progress/commit state, transport outcome,
observer outcome, and safe error type/code/parameter value from spec Section
13. Prove removal—not
presentation masking—of body digests, tool names, arbitrary messages, auth,
prompt, response, bridge, signature, and account identifiers. Prove stream
fields survive diagnostic clone/JSON/Sentry serialization and optional reporter
failure is inert. HTTP audit, gateway/adapter recording, runtime logger, and CLI
formatting are deliberately integrated and tested in Task 15.

```sh
mise exec -- go test ./internal/diagnostics -run 'Test(Diagnostic|Reporter|Sentry)' -count=1
```

**Step 4: Implement, verify, and commit**

```sh
mise exec -- go test -race ./internal/meter ./internal/diagnostics -count=1
git diff --check
scripts/stage-exact.sh --task 7
git commit -m "feat: meter providers and harden diagnostics"
```

---

## Task 8: Make HTTP admission the sole body/auth owner and bound the server

**Files:**

- Modify: `internal/httpserver/body.go`
- Create: `internal/httpserver/body_test.go`
- Create: `internal/httpserver/admission.go`
- Create: `internal/httpserver/admission_test.go`
- Create: `internal/httpserver/limit_listener.go`
- Create: `internal/httpserver/limit_listener_test.go`
- Create: `internal/httpserver/recovery.go`
- Create: `internal/httpserver/recovery_test.go`
- Create: `internal/httpserver/serverlog.go`
- Create: `internal/httpserver/serverlog_test.go`
- Modify: `internal/httpserver/handler.go`
- Modify: `internal/httpserver/handler_test.go`
- Modify: `internal/httpserver/lifecycle.go`
- Modify: `internal/httpserver/lifecycle_internal_test.go`
- Modify: `internal/httpserver/lifecycle_test.go`

**Step 1: Add red body/auth/admission tests**

Cover exact unpinned `X-Codex-Proxy-Key`, duplicate/comma/control rejection,
header removal, pinned legacy auth, auth-before-body, protected-slot 429,
single buffering, read-only view, clone ownership, zeroing, cancellation, panic,
and no view escape.

```sh
mise exec -- go test ./internal/httpserver -run 'Test(BodyView|Protected|MultiProviderAuth|PinnedAuth)' -count=1
```

**Step 2: Implement body ownership and remove downstream rereads**

Attach `provider.BodyView` to context; the outer middleware alone zeroes the
original. Add only a temporary bridge for old pinned surface code and delete it
when the adapter lands.

**Step 3: Add red listener/recovery tests**

Cover token-before-accept, exactly-once release, bounded backlog behavior,
shutdown unblock, 1 MiB headers, HTTP/2/h2c refusal, fixed timeouts, no global
write timeout, bounded value-free server logging, and pre/post-commit panic
terminalization.

```sh
mise exec -- go test ./internal/httpserver -run 'Test(LimitListener|RuntimeServer|PanicRecovery|ServerErrorLog)' -count=1
```

**Step 4: Implement and verify**

```sh
mise exec -- go test -race ./internal/httpserver -count=20
git diff --check
scripts/stage-exact.sh --task 8
git commit -m "feat: bound HTTP admission and body ownership"
```

---

## Task 9: Extract the immutable model registry

**Files:**

- Modify: `internal/modelregistry/registry.go`
- Create: `internal/modelregistry/registry_test.go`
- Modify: `internal/codex/catalog.go`
- Modify: `internal/codex/catalog_test.go`
- Modify: `internal/surface/anthropic.go`
- Modify: `internal/surface/anthropic_test.go`
- Modify: `internal/surface/model_variants.go`
- Modify: `internal/surface/dynamic_models_test.go`

**Step 1: Port behavior into red registry tests**

Cover configured/generated/callable compatibility aliases, collisions,
denylist, `[1m]`, extended context, effort, service tier, subscription targets,
stable fingerprint, exact sorted IDs, pre-encoded metadata, size/count limits,
detail/resolve parity, atomic refresh, borrowed lifetime, and exactly-one
release on callback/error/cancel/panic.

```sh
mise exec -- go test ./internal/modelregistry -run 'Test(Snapshot|Resolve|Range|Detail|Refresh|Compatibility|Limits)' -count=1
```

Expected red: the Task 5 compiling registry skeleton returns no selection/view,
so the first exact alias/snapshot assertion fails rather than compilation.

**Step 2: Implement registry and connect catalogue publication**

Publish a whole valid snapshot only after both subscription inputs are
validated. Never clone the 5 MiB catalogue per request. Keep selection metadata
bounded and immutable until release.

**Step 3: Remove duplicate surface selection logic and regress**

```sh
mise exec -- go test ./internal/modelregistry ./internal/codex ./internal/router ./internal/surface -count=1
mise exec -- go test -race ./internal/modelregistry -count=20
```

**Step 4: Commit**

```sh
scripts/stage-exact.sh --task 9
git commit -m "refactor: extract immutable model registry"
```

---

## Task 10A: Implement the isolated transparent Anthropic transport lane

**Files:**

- Create: `internal/anthropictransport/client.go`
- Create: `internal/anthropictransport/client_test.go`
- Create: `internal/anthropictransport/headers.go`
- Create: `internal/anthropictransport/headers_test.go`
- Create: `internal/anthropictransport/relay.go`
- Create: `internal/anthropictransport/relay_test.go`
- Create: `internal/anthropictransport/usage.go`
- Create: `internal/anthropictransport/usage_test.go`
- Create: `internal/anthropictransport/testdata/request_headers.json`
- Create: `internal/anthropictransport/testdata/response_headers.json`
- Create: `internal/anthropictransport/testdata/response_3xx.json`
- Create: `internal/anthropictransport/testdata/h1_trailers.raw`
- Create: `internal/anthropictransport/testdata/h2_trailers.json`
- Create: `internal/anthropictransport/testdata/sse_cumulative_usage.txt`
- Create: `internal/anthropictransport/testdata/sse_unknown_malformed.txt`
- Create: `internal/anthropictransport/testdata/discovery_valid.json`
- Create: `internal/anthropictransport/testdata/discovery_invalid_encoding.json`
- Modify: `internal/anthropictransport/catalog.go`
- Modify: `internal/anthropictransport/count.go`

**Step 1: Add red request/header security tests**

First add compiling client/header/relay constructor stubs under the Task 5
package skeleton; each returns a typed fixed unsupported error. Then cover fixed
origin, no environment proxy/cookies/redirects/auto-decompression,
the full transparent header matrix, simultaneous auth headers, duplicate
ambiguity, local/hop stripping, raw body/query, media/content encoding,
internal Anthropic-only closed builder, invalid-UA omission, and exact cross-
provider credential absence. The literal request matrix includes dynamic
`Connection` nominations; every cookie/proxy/forwarding/Via field; request
trailers; absent, one identity, non-identity, and duplicate content encoding;
and simultaneous ordered Anthropic capability values.

```sh
mise exec -- go test ./internal/anthropictransport -run 'Test(Client|RequestHeaders|InternalHeaders|Origin|Redirect|Proxy)' -count=1
```

**Step 2: Add red response/stream bound tests**

Cover raw status/entity/header order and every response denylist member:
`Connection` plus each nominated field, `Keep-Alive`, proxy auth fields, `TE`,
`Transfer-Encoding`, `Upgrade`, `Set-Cookie`, `Set-Cookie2`, `Forwarded`, every
`X-Forwarded-*`, `X-Real-IP`, `Via`, `Location`, `Refresh`, `Alt-Svc`, upstream
`Trailer`, and upstream `Content-Length`. Cover permitted multi-value order;
predeclared surviving HTTP/1.1 and HTTP/2 trailer values; preserved 3xx status
and body with redirect targets stripped; aggregate and per-block one-byte
boundaries; `E_peak` retained allocation; non-stream cap detachment;
cumulative SSE usage semantics; unknown events; malformed/overflow observation;
pings; idle timeout; blocked writer; cancellation; FD/goroutine convergence;
and no retry. Transparent inference/detail/count preserve absent or one
upstream content encoding byte-for-byte; internally parsed discovery accepts
only absent/single identity and falls back locally on gzip, br, or duplicates.
`TestRedirectFollowingClientCannotLeakCredentials` drives a redirect-following
downstream client through a 3xx fixture carrying `Location`, `Refresh`, and
`Alt-Svc`, plants OAuth, `x-api-key`, and local-key canaries, and proves the
attacker endpoint receives zero requests while the original status/body remain
visible.

```sh
mise exec -- go test ./internal/anthropictransport -run 'Test(Relay|Trailer|Metadata|Observer|SSE|Cancellation|Idle|Downstream|RedirectFollowing)' -count=1
```

**Step 3: Implement and commit the Anthropic transport in Lane C**

Relay bytes before optional observation. Give discovery and the shared internal
Anthropic-call path their exact identity-only response rules and bounded
locally parsed bodies. Commit the lane
without touching `internal/codex`, any transition file, or a shared plan/config
file. Implement the Task 5 native discovery/detail/count interfaces; native
count acquires/releases one native provider-capacity token and never receives a
transition observer.

```sh
mise exec -- go test -race ./internal/anthropictransport -count=20
git diff --check
scripts/stage-exact.sh --task 10a
git commit -m "feat: add bounded transparent Anthropic transport"
```

The agent reports this single commit hash. The primary rejects it unless every
changed path is in the exact 10A list and the fixture names above are complete.

---

## Task 10B: Apply primary-owned Codex metadata-cap parity

**Files:**

- Modify: `internal/codex/transport.go`
- Modify: `internal/codex/transport_test.go`

**Step 1: Add the red parity matrix**

After cherry-picking 10A, add one-byte-under/exact/one-byte-over header and
trailer cases for both HTTP versions plus cancellation/release assertions.
Add `TestCodexHTTP2MetadataRetainedAllocation`, which simultaneously presents
a near-1 MiB initial block and near-1 MiB trailer block and proves the frozen
2 MiB retained-allocation term without a third aggregate copy. Run:

```sh
mise exec -- go test ./internal/codex \
  -run 'TestCodex(MetadataCap|HTTP2MetadataRetainedAllocation)' -count=1
```

Expected red is the missing external aggregate metadata cap/allocation bound,
not a changed credential or SSE assertion.

**Step 2: Implement, regress, and commit separately**

Apply the same aggregate response metadata cap without changing Codex
credential, retry, translation, or SSE behavior.

```sh
mise exec -- go test ./internal/codex \
  -run 'TestCodex(MetadataCap|HTTP2MetadataRetainedAllocation)' -count=1
mise exec -- go test -race ./internal/anthropictransport ./internal/codex -count=20
git diff --check
scripts/stage-exact.sh --task 10b
git commit -m "fix: cap Codex response metadata"
```

---

## Task 10C: Implement bounded source-summary projection primitives

This primary-owned prerequisite lands before either summary generator. It does
not perform target bridge injection or manage session state.

**Files:**

- Create: `internal/transition/scanner.go`
- Create: `internal/transition/scanner_test.go`
- Create: `internal/transition/summary_schema.go`
- Create: `internal/transition/summary_schema_test.go`
- Create: `internal/transition/mutator.go`
- Create: `internal/transition/mutator_test.go`
- Modify: `internal/transition/stateless.go`
- Create: `internal/transition/stateless_test.go`

**Step 1: Add compiling APIs and red fixed-memory tests**

Declare scanner/schema/mutator APIs with fixed invalid results. Cover depth 64,
the exact 16 KiB descriptor/frame/state layout, 256 members per object and 768
total, one-over rejection, duplicate/escaped keys, decoded UTF-8 key ordering,
unknown max-sized values, invalid UTF-8/controls, closed summary schema, and the
allocation ceiling without envelope copies.

```sh
mise exec -- go test ./internal/transition -run 'Test(Scanner|SummarySchema|Scratch|Allocation)' -count=1
```

Expected red: the fixed invalid result reaches the first bounded scanner
assertion; compilation and existing marker tests remain green.

**Step 2: Add red source-summary projection goldens**

For both Anthropic and Codex source envelopes, assert a fixed-scratch span
projector that scans the borrowed outer `BodyView` and writes normalized source
elements directly into a caller-supplied bounded builder. It allocates no
request-sized intermediate and owns/releases no provider request. Cover
verified proxy-marker cleanup, boundary-only thinking removal, inclusion of the
already-active prior bridge, explicit exclusion of any not-yet-accepted
candidate bridge, visible/tool/image/document preservation required by the
summary schema, deterministic bytes, no mutation of the shared outer body, and
scratch cleanup on success/error/cancel/panic. The API accepts no target
credentials and performs no target bridge injection.

```sh
mise exec -- go test ./internal/transition -run '^TestSourceSummaryProjection' -count=1
```

Expected red: the compiling projector returns its fixed invalid result at the
first exact-span assertion; it must not fail through an allocation or missing
symbol.

Add `TestStatelessProjection` for both providers across ordinary,
verified-marker, unmarked native opaque/redacted thinking, and ambiguous-legacy
bodies separately for inference and count. It proves Anthropic-bound verified
blocks alone are removed into an owned clone, all unverified native thinking
and every ordinary Codex-bound body borrow byte-identical bytes, ambiguous
legacy always receives the fixed 409 without the epoch heuristic, the outer
body never changes, and no store/session/coordinator dependency exists.
Borrowed and changed-owned results obey the same exactly-once release API;
owned clones are bounded/zeroed on success/error/cancel/panic.

```sh
mise exec -- go test ./internal/transition -run '^TestStatelessProjection' -count=1
```

Expected red: the Task 5 compiling stateless projector returns its fixed
invalid result at the first ordinary-provider assertion.

**Step 3: Implement, verify, and commit**

```sh
mise exec -- go test ./internal/transition -run '^TestSourceSummaryProjection' -count=1
mise exec -- go test ./internal/transition -run '^TestStatelessProjection' -count=1
mise exec -- go test -race ./internal/transition -run 'Test(Scanner|SummarySchema|Scratch|Allocation|SourceSummaryProjection|StatelessProjection)' -count=20
git diff --check
scripts/stage-exact.sh --task 10c
git commit -m "feat: add bounded source summary projection"
```

---

## Task 11: Implement both target adapters and both summary generators

**Files:**

- Modify: `internal/anthropictransport/adapter.go`
- Modify: `internal/anthropictransport/catalog.go`
- Modify: `internal/anthropictransport/count.go`
- Create: `internal/anthropictransport/adapter_test.go`
- Modify: `internal/anthropictransport/summary.go`
- Create: `internal/anthropictransport/summary_test.go`
- Modify: `internal/surface/adapter.go`
- Modify: `internal/surface/count.go`
- Create: `internal/surface/adapter_test.go`
- Modify: `internal/surface/summary.go`
- Create: `internal/surface/summary_test.go`
- Modify: `internal/surface/anthropic.go`
- Modify: `internal/surface/messages_test.go`
- Modify: `internal/translate/events.go`
- Modify: `internal/translate/events_test.go`
- Modify: `internal/httpserver/body.go`
- Modify: `internal/httpserver/body_test.go`
- Modify: `internal/httpserver/handler.go`
- Modify: `internal/httpserver/handler_test.go`

**Step 1: Add red adapter commitment tests**

Cover exact once `CommitResponse`, all acceptance results, final precommit
`Reject`, no adapter-owned `Finished`, post-commit outcomes, streaming and
buffered behavior, no native retry, existing Codex safe retry/overflow, and
one observer across the full Codex retry loop. Every unpinned Codex thinking
block must use Task 1's `cdxp1` codec both when encrypted continuity exists and
when it does not; the old 64-hex form remains only a compatibility input.

```sh
mise exec -- go test ./internal/anthropictransport ./internal/surface -run 'Test(Adapter|Commit|Reject|Outcome|Retry)' -count=1
```

**Step 2: Refactor Codex surface behind `gateway.Adapter`**

Preserve translation, isolation, effort, usage, and overflow behavior. Do not
cross subscriptions or create a second request-sized clone. Delete Task 8's
temporary `r.Body` compatibility bridge and `surface.readRequestBody`; pinned
and unpinned adapters must consume only the context `BodyView`. Add a counting
reader/allocation test proving one outer read, no second full-body copy, and
exact clone zero/release on every result.

**Step 3: Add red summary tests**

Cover exact provider envelopes/statuses/roles/items, visible-text concat,
thinking discard, tool/refusal/unknown rejection, request/response/content
bounds, no tools/stream, source model/subscription hard pin, caller-header
isolation both ways, timeout/cancel, usage even on invalid body, and zeroing.
For each source, assert the exact outgoing provider request produced from Task
10C's projection: verified restart-marker cleanup, boundary-thinking removal,
prior bridge inclusion, the fixed instruction, committed source model and
source credential only, no tools, `stream:false` for Anthropic and
`stream:true` SSE with the spec's three stream bounds for Codex, one bounded
clone, and
exactly-once zero/release. Anthropic-source requests use only the closed
internal header builder; Codex-source requests ignore native headers and use
only the committed Codex subscription credentials. The summary generator is
the sole owner of that final encoded `M×H` provider-request builder: it invokes
Task 10C's no-clone span projector directly into the builder, never receives an
intermediate body, and zeroes/releases the builder exactly once on every path.

Add concrete pool-identity tests: the Anthropic summary generator acquires and
releases the identical injected normal-native pool used by native inference,
count, and model detail; each Codex summary generator uses the identical normal
pool for its committed subscription that Codex inference/count uses. Discovery
uses only its separate discovery pool. Barriered exhaustion/cancel/panic tests
prove there is no hidden summary-only pool or leaked token.

```sh
mise exec -- go test ./internal/anthropictransport ./internal/surface -run '^Test.*Summary' -count=1
```

**Step 4: Implement usage callbacks, regress, and commit**

Both target adapters receive a narrow injected usage callback and invoke it
only for a complete valid observation; reporter failure cannot change their
wire outcome. Summary generators return their valid observation to the
coordinator even when summary content is invalid, as frozen by the contract.
Implement the Task 5 Codex provider-count interface without routing it through
inference `Adapter.Serve`; count accepts no observer and performs no transition
callback. Regress the already-complete 10A native catalogue/detail/count
assertions while wiring concrete constructors; no native operation is deferred
from 10A to this task.

```sh
mise exec -- go test ./internal/anthropictransport ./internal/surface ./internal/translate ./internal/codex -count=1
mise exec -- go test -race ./internal/anthropictransport ./internal/surface -count=20
scripts/stage-exact.sh --task 11
git commit -m "feat: add provider adapters and bounded summaries"
```

---

## Task 12: Implement gateway routing, discovery, detail, and token counting

**Files:**

- Create: `internal/gateway/handler.go`
- Create: `internal/gateway/handler_test.go`
- Create: `internal/gateway/discovery.go`
- Create: `internal/gateway/discovery_test.go`
- Create: `internal/gateway/count.go`
- Create: `internal/gateway/count_test.go`
- Create: `internal/gateway/observer.go`
- Create: `internal/gateway/observer_test.go`
- Modify: `internal/httpserver/handler.go`
- Modify: `internal/httpserver/handler_test.go`

**Step 1: Add red endpoint/dispatch tests**

Cover methods/Allow, exact path/query/media parsing, strict root model and
session scanners, exact Codex-alias wins, arbitrary native model fallback,
pinned bypass, one snapshot/release, and 404/400/405/415 behavior. An absent
`x-claude-code-session-id` is valid and takes an explicit stateless dispatch
branch through exactly one `Coordinator.PrepareInference` call for both native
and Codex inference. The returned stateless prepared request has the normal
commit observer/release contract but performs no empty-key store lookup, entry,
gate, pin, binding, pending transition, summary, bridge, generation, TTL, or
LRU mutation. It uses Task 10C's closed stateless matrix: Anthropic removes
only verified `cdxp1`, preserves all unverified native thinking, and rejects
ambiguity; Codex receives byte-identical input for its existing adapter policy,
with the same fixed ambiguity rejection.

```sh
mise exec -- go test ./internal/gateway -run 'Test(Dispatch|Endpoint|ModelScan|Session|StatelessWithoutSession|Snapshot)' -count=1
```

**Step 2: Add red discovery/detail tests**

Cover limit normalization, invalid cursors/keys, bounded zero-copy record spans,
closed root parsing, collisions, sorting, exact local 200/body/headers, local-
only fallback for every upstream failure/encoding/overflow, local alias detail,
native detail passthrough, and registry release on every exit.

```sh
mise exec -- go test ./internal/gateway -run 'Test(Discovery|ModelDetail|RegistryRelease)' -count=1
```

**Step 3: Add red count-dispatch contract tests**

With a fake coordinator, cover native pass-through, Codex count behavior, same
registry selection as inference, exactly one `ProjectForCount` call, projection
body dispatch, and exactly-once projection release on success/error/cancel/
panic. Add the absent-session count path: provider resolution and normal count
dispatch occur through exactly one `Coordinator.ProjectForCount` call returning
Task 10C's stateless projection, while creating no store/session object.
For native/Codex and present/absent session, the event log must prove exactly:
snapshot acquire with immediate deferred release; `ProjectForCount`; provider
capacity acquire and provider call while snapshot and any borrowed selection
remain valid; provider-capacity release; `CountProjection.Release`;
`Snapshot.Release`; then outer-body invalidation. Repeat that exact-once order
on success, provider error, cancellation, and panic. Concrete bridge, cleanup,
and state-purity behavior belongs to Task 14.

```sh
mise exec -- go test ./internal/gateway -run '^TestCountDispatch' -count=1
```

**Step 4: Implement handler and tracking observer**

The gateway owns normal `Finished`, validates outcome/observer pairing, and
uses atomic internal termination on invalid return/panic. Mount it only on
unpinned routes; pinned routes remain Codex-only.

Add one event-log lifecycle matrix for normal, rejected, canceled,
invalid-outcome, callback-panic, and adapter-panic paths. It must prove exactly
these path-specific terminal sequences, with body/snapshot still valid during
adapter callbacks:

- accepted response: gateway `Finished` exactly once, then releases;
- valid precommit `Reject` or noncommitted `CommitResponse` result: the returned
  result is already terminal and no additional callback occurs;
- pre-accept cancellation: the watcher/observer performs cancellation
  terminalization and the gateway adds no `Finished` or panic termination;
- post-accept client cancellation: the accepted outcome receives exactly one
  gateway `Finished(PostClientCanceled)` before releases; post-accept stream
  failure analogously receives its exact `PostCommitOutcome`;
- invalid outcome, callback panic, or adapter panic: exactly one atomic
  `TerminateInternalPanic` before releases.

Every inference path—including absent session—proves one
`PrepareInference`, normal observer semantics, and
`PreparedRequest.Release -> Snapshot.Release -> outer BodyView invalidation`,
exactly once. Discovery/detail/count use their dedicated Task 5 contracts, and
every count proves one `ProjectForCount`, provider capacity before dispatch, no
inference observer, and projection release after the provider call on
success/error/cancel/panic followed by snapshot release and outer-body
invalidation in the Step-3 order. Stateless cases additionally prove zero store
operations. Barrier tests cover both orders of
the cancellation/commit race and the same release sequence after each resolved
terminal state.

**Step 5: Verify and commit**

```sh
mise exec -- go test -race ./internal/gateway ./internal/httpserver -count=20
git diff --check
scripts/stage-exact.sh --task 12
git commit -m "feat: add provider-neutral gateway surface"
```

---

## Task 13: Complete target mutation, anchor injection, and provenance

**Files:**

- Modify: `internal/transition/scanner.go`
- Modify: `internal/transition/scanner_test.go`
- Modify: `internal/transition/summary_schema.go`
- Modify: `internal/transition/summary_schema_test.go`
- Modify: `internal/transition/mutator.go`
- Modify: `internal/transition/mutator_test.go`
- Create: `internal/transition/anchor.go`
- Create: `internal/transition/anchor_test.go`
- Modify: `internal/translate/keyfile.go`
- Modify: `internal/translate/keyfile_test.go`

**Step 1: Add the compiling anchor API and target-projection reds**

Keep Task 10C's scanner/schema/source projection green. Add only compiling
anchor/target-injection APIs with fixed invalid results, then cover the closed
handoff schema's string/content/array limits and allocation ceiling.

```sh
mise exec -- go test ./internal/transition -run 'Test(TargetProjection|AnchorAPI|SummarySchema)' -count=1
```

**Step 2: Add red mutation/anchor goldens**

Cover sanitation order, source-projection regression, cleanup through Task 1's
verified marker codec on every Anthropic path, legacy policy, injection
wrapper/placement, no synthetic user, exact encoder bytes,
overhead fail-open, decoded UTF-8 key sort, number text, arrays, cache-control
projection, HMAC ordinal matching, suspension, and no raw-content retention.
Add the exact legacy-build routing matrix:
same-provider and switched-provider requests × absent, invalid, and duplicate
`User-Agent` × ordinary and ambiguous-legacy thinking. Optional user agent is
silently omitted and never causes a route-dependent 400; every ordinary case
continues, and only an actually ambiguous legacy thinking block without an
exact verified build match receives the fixed compatibility 409.

```sh
mise exec -- go test ./internal/transition -run 'Test(Mutator|Anchor|Marker|RestartCleanup|Injection|LegacyUserAgent)' -count=1
```

**Step 3: Implement fixed-memory algorithms and harden key loading**

Require exactly one 32-byte `0600` persistent signature key for
multi-provider startup. Keep pinned-only compatibility construction explicit in
tests; do not silently warn and continue on the gateway path.

**Step 4: Verify and commit**

```sh
mise exec -- go test -race ./internal/transition ./internal/translate -count=20
git diff --check
scripts/stage-exact.sh --task 13
git commit -m "feat: add bounded handoff mutation and provenance"
```

---

## Task 14: Implement the transition coordinator and commitment state machine

**Files:**

- Create: `internal/transition/store.go`
- Create: `internal/transition/store_test.go`
- Modify: `internal/transition/coordinator.go`
- Create: `internal/transition/coordinator_test.go`
- Create: `internal/transition/observer.go`
- Create: `internal/transition/observer_test.go`
- Create: `internal/transition/count_projection_test.go`
- Create: `internal/transition/capacity_test.go`
- Modify: `internal/gateway/handler.go`
- Modify: `internal/gateway/handler_test.go`

**Step 1: Add red store/gate tests**

Cover client-key plus canonical-session identity, distinct-subagent hard stop,
one inference per session, four waiters, pins separate from gates, 1024-entry/
32 MiB/TTL/LRU limits, referenced-entry eviction exclusion, reservation
accounting, retry identity, stale generation, pending reuse, and cancellation.
`TestAbsentSessionIsStateless` crosses inference/count and both providers and
proves no store lookup/allocation, gate, pin, pending/binding/bridge state,
summary, generation, TTL, or LRU change while preserving exactly one
coordinator call, the stateless commit observer, and exactly-once projector/
prepared/count release.

```sh
mise exec -- go test ./internal/transition -run 'Test(Session|AbsentSession|Gate|Waiter|LRU|Reservation|Retry)' -count=1
```

**Step 2: Add red transition and response-race tests**

Cover first binding, same-provider model changes, both provider directions,
repeated switches, failed-open summaries, tool loops, active/suspended bridge,
summary attribution, exact state install/replace/clear, accepted/rejected/
canceled/conflict/write-failed/internal-panic, and barriers at every logical
commit/cancellation/panic boundary named in the spec.

```sh
mise exec -- go test ./internal/transition ./internal/gateway -run 'Test(Prepare|Switch|Bridge|Commit|Cancel|Conflict|Panic)' -count=1
```

**Step 3: Add red count-purity and capacity-order tests**

For `ProjectForCount`, cover unbound/active/suspended/provider-change crossed
with Anthropic/OpenAI; verified-marker cleanup; eligible-anchor bridge
injection; clone zero/release; pin release before upstream; and byte-for-byte
unchanged binding, generation, pending transition, bridge, suspension, TTL, and
LRU state. Capacity tests use barriered acquisition logs to prove the frozen
order: handoff semaphore, previous-provider capacity, release both, then target
provider capacity. Cover handoff/source/target exhaustion, fail-open behavior,
cancel and panic after every acquisition, no reverse acquisition, and count/
target capacity release.

```sh
mise exec -- go test ./internal/transition ./internal/gateway \
  -run 'Test(CountProjection|CountDispatch|Capacity|AcquisitionOrder)' -count=1
```

**Step 4: Implement coordinator and integrate gateway**

Install every cleanup defer immediately after acquisition. `ProjectForCount`
clones a state snapshot and releases its pin before return. The prepared
observer is the only component allowed to atomically commit transition state;
the gateway remains the only normal `Finished` owner.
When the canonical session is absent, both coordinator methods bypass the store
entirely, invoke Task 10C's `StatelessProjector` once, and wrap its result in the
same outward observer/release contracts without creating state.

**Step 5: Stress, verify, and commit**

```sh
mise exec -- go test -race -count=50 ./internal/transition ./internal/gateway \
  -run 'Test(Prepare|Switch|Bridge|Commit|Cancel|Conflict|Panic|CountProjection|AbsentSession|Capacity|AcquisitionOrder)'
git diff --check
scripts/stage-exact.sh --task 14
git commit -m "feat: coordinate bounded semantic handoffs"
```

---

## Task 15: Compose runtime, readiness, startup identity, and lifecycle

**Files:**

- Modify: `internal/cli/cli.go`
- Modify: `internal/cli/cli_test.go`
- Modify: `internal/cli/port.go`
- Modify: `internal/cli/port_test.go`
- Modify: `internal/cli/task4_test.go`
- Modify: `internal/httpserver/evidence.go`
- Modify: `internal/httpserver/handler.go`
- Modify: `internal/health/health.go`
- Create: `internal/health/health_test.go`
- Modify: `internal/acceptance/preflight.go`
- Modify: `internal/acceptance/preflight_test.go`
- Modify: `internal/contracts/contracts_external_test.go`
- Create: `internal/contracts/cleanup_panic_test.go`
- Create: `internal/gateway/metering_test.go`
- Modify: `internal/gateway/observer.go`
- Modify: `internal/gateway/observer_test.go`
- Modify: `internal/httpserver/handler_test.go`
- Modify: `internal/cli/runtime_log.go`
- Modify: `internal/cli/runtime_log_test.go`
- Modify: `internal/cli/usage_test.go`
- Modify: `internal/surface/adapter.go`
- Modify: `internal/surface/adapter_test.go`
- Modify: `internal/anthropictransport/adapter.go`
- Modify: `internal/anthropictransport/adapter_test.go`
- Modify: `internal/transition/coordinator.go`
- Modify: `internal/transition/coordinator_test.go`
- Create: `internal/store/datadir_lock.go`
- Create: `internal/store/datadir_lock_test.go`

**Step 1: Add compiling lock API, then red lock/composition/readiness tests**

First declare the data-lock API with a fixed unavailable result so all callers
compile. Derive the stable lock pathname as `<canonical-absolute-DATA_DIR>.codex-proxy.lock`
in the same canonical no-symlink parent; it is a no-follow owner-only regular
`0600` sidecar and never lives inside the replaceable data directory.

```sh
mise exec -- go test ./internal/store -run '^TestDataDirLock' -count=1
```

Expected red: the compiling lock returns its fixed unavailable result at the
first exclusive-acquisition assertion.

Implement only the stable sidecar lock and rerun the identical command green,
then its process/race matrix:

```sh
mise exec -- go test ./internal/store -run '^TestDataDirLock' -count=1
mise exec -- go test -race ./internal/store -run '^TestDataDirLock' -count=20
```

Assert construction/shutdown order, no listener on invalid config/artifact/key,
signature key fail-closed, gateway on unpinned only, pinned Codex unchanged,
Anthropic client independent, local readiness only, exact provider-independent
health/ready JSON, no-query rules, startup ID after bind, `O_EXCL` `0600`
handshake, bind/stale/symlink/wrong-process failures, and idle connection close.
Acquire that same-parent sidecar lock before inspecting or opening the target
directory, keys, SQLite/WAL/SHM, or logs; a second server or maintenance
operation fails closed with a fixed value-free error. Hold one stable lock-file
identity through any data-directory rename and parent fsync. Test stale
metadata, live holder, cancel, panic, abnormal child death, exactly-once
release, and barriered refusal by a server/second maintenance process before,
during, and immediately after a directory swap. The lock guards the entire
runtime lifetime and is the sole cooperative liveness oracle for lock-aware
binaries; Task 16 adds the non-locking legacy-process stop proof required for
the first upgrade.

```sh
mise exec -- go test ./internal/cli ./internal/health ./internal/httpserver ./internal/acceptance \
  -run 'Test(Composition|Readiness|Health|StartupID|Lifecycle|Pending)' -count=1
```

**Step 2: Integrate metering and diagnostics end to end**

Wire adapter inference observations and coordinator summary observations into
the provider-aware recorder. Prove actual native, Codex, and handoff rows;
source-attributed handoff provider/route/model/subscription with parent ID;
nullable pre-route failure logs; no-row observer cases; and exact CLI header,
order, counters, and group ratios. Exercise every Section-13 enum and safe
error grammar through `requestAudit -> RequestCompletion -> runtimeLogger ->
diagnostics.Event`, including stream fields, HTTP/meter allowlists, JSONL, and
Sentry. Optional record/report failures must not change provider bytes.

Add `TestConcreteSharedProviderCapacityAndEnvelope`: compose the real
constructors and prove exactly one normal native pool and one normal pool per
Codex subscription are shared by inference/count/native-detail/source-summary;
discovery alone uses its dedicated pool. Saturate native inference, Codex
inference, both source-summary directions, count, native detail, and discovery
under the configured metadata blocks and prove the reviewed acquisition order,
failure behavior, token release, and complete 512 MiB retained-memory envelope.

```sh
mise exec -- go test ./internal/gateway ./internal/httpserver ./internal/cli ./internal/surface ./internal/anthropictransport ./internal/transition \
  -run 'Test(MeteringIntegration|RequestAudit|RuntimeLogger|UsageCLI|HandoffUsage|ConcreteSharedProviderCapacityAndEnvelope)' -count=1
```

**Step 3: Compose all concrete packages in CLI**

Normal serve requires a valid non-pending compatibility policy. Probe mode
remains the sole pending exception. Generate startup ID only after successful
bind. Stop intake, cancel active requests, stop coordinator, close transports,
close SQLite, remove acceptance temporaries, then exit.

**Step 4: Assert final contracts and every panic cleanup boundary**

Upgrade the aggregate external-package assertions from Task 5's skeletons to
the final concrete constructors. `TestCleanupAfterInjectedPanic` injects a
panic immediately after every gate, pin, semaphore, body, reservation, clone,
summary buffer, observer, connection, and snapshot acquisition. It asserts
exactly-once release/zeroing, terminal event ownership, and goroutine/FD
convergence.

```sh
mise exec -- go test -race ./internal/contracts -run 'Test(FinalConcreteContracts|CleanupAfterInjectedPanic)' -count=50
```

**Step 5: Regress all existing Codex behavior**

```sh
mise exec -- go test ./internal/store -run '^TestDataDirLock' -count=1
mise exec -- go test -race ./internal/store -run '^TestDataDirLock' -count=20
mise exec -- go test ./internal/cli ./internal/health ./internal/httpserver ./internal/acceptance \
  -run 'Test(Composition|Readiness|Health|StartupID|Lifecycle|Pending)' -count=1
mise exec -- go test ./internal/gateway ./internal/httpserver ./internal/cli ./internal/surface ./internal/anthropictransport ./internal/transition \
  -run 'Test(MeteringIntegration|RequestAudit|RuntimeLogger|UsageCLI|HandoffUsage|ConcreteSharedProviderCapacityAndEnvelope)' -count=1
mise exec -- go test ./internal/cli ./internal/httpserver ./internal/surface ./internal/router ./internal/codex ./internal/translate -count=1
mise exec -- go test -race ./internal/cli ./internal/httpserver -count=20
```

**Step 6: Commit**

```sh
scripts/stage-exact.sh --task 15
git commit -m "feat: compose the multi-provider gateway runtime"
```

---

## Task 16: Add reproducible verification, secret scanning, and operator docs

**Files:**

- Modify: `Makefile`
- Modify: `internal/security/secret_scan_test.go`
- Create: `internal/store/backup.go`
- Create: `internal/store/backup_test.go`
- Create: `internal/store/testdata/backup_manifest_v1.json`
- Create: `internal/cli/data.go`
- Create: `internal/cli/data_test.go`
- Modify: `internal/cli/cli.go`
- Modify: `internal/cli/cli_test.go`
- Create: `internal/settingsbackup/backup.go`
- Create: `internal/settingsbackup/backup_test.go`
- Create: `internal/settingsbackup/process_darwin.go`
- Create: `internal/settingsbackup/process_darwin_test.go`
- Create: `internal/settingsbackup/process_other.go`
- Create: `internal/settingsbackup/testdata/backup_captured_present_v1.json`
- Create: `internal/settingsbackup/testdata/backup_captured_absent_v1.json`
- Create: `internal/settingsbackup/testdata/backup_sealed_pp_v1.json`
- Create: `internal/settingsbackup/testdata/backup_sealed_pa_v1.json`
- Create: `internal/settingsbackup/testdata/backup_sealed_ap_v1.json`
- Create: `internal/settingsbackup/testdata/backup_sealed_aa_v1.json`
- Create: `internal/settingsbackup/testdata/recovery_intent_pp_v1.json`
- Create: `internal/settingsbackup/testdata/recovery_prepared_pp_v1.json`
- Create: `internal/settingsbackup/testdata/recovery_quarantined_pp_v1.json`
- Create: `internal/settingsbackup/testdata/recovery_published_pp_v1.json`
- Create: `internal/settingsbackup/testdata/recovery_intent_pa_v1.json`
- Create: `internal/settingsbackup/testdata/recovery_prepared_pa_v1.json`
- Create: `internal/settingsbackup/testdata/recovery_published_pa_v1.json`
- Create: `internal/settingsbackup/testdata/recovery_intent_ap_v1.json`
- Create: `internal/settingsbackup/testdata/recovery_quarantined_ap_v1.json`
- Create: `cmd/claude-settings-preimage/main.go`
- Create: `cmd/claude-settings-preimage/main_test.go`
- Create: `internal/acceptance/operator_docs_test.go`
- Create: `internal/acceptance/runbook_contract_test.go`
- Create: `internal/acceptance/claude_settings_preimage_test.go`
- Create: `scripts/claude-settings-preimage.sh`
- Modify: `README.md`
- Modify: `docs/OPERATIONS.md`
- Modify: `docs/DEFERRED.md`
- Modify: `internal/acceptance/README.md`

**Step 1: Add red Make-target contract tests**

Require exact non-live targets: `fmt-check`, `vet`, `test`, `test-race`,
`test-repeat`, `test-leaks`, `test-migrations`, `test-fixtures`, `secret-scan`,
and `verify`. Require that none invokes a live/paid test or rewrites source.

```sh
mise exec -- go test ./internal/security -run '^TestMakeVerificationTargets$' -count=1
```

Expected red: targets are absent.

**Step 2: Implement these literal target recipes and secret corpus**

```make
fmt-check:
	@out="$$(mktemp)"; trap 'rm -f "$$out"' EXIT; \
	  git ls-files -z --cached --others --exclude-standard -- '*.go' | \
	  xargs -0 $(MISE) exec -- gofmt -l >"$$out"; test ! -s "$$out"
vet:
	$(GO) vet ./...
test:
	$(GO) test -count=1 ./...
test-race:
	$(GO) test -race -count=1 ./...
test-repeat:
	$(GO) test -race -count=50 \
	  ./internal/contracts ./internal/transition ./internal/gateway \
	  ./internal/anthropictransport ./internal/httpserver ./internal/modelregistry
test-leaks:
	$(GO) test -count=20 \
	  ./internal/contracts ./internal/transition ./internal/gateway \
	  ./internal/anthropictransport ./internal/httpserver ./internal/phase0 \
	  -run 'Test(Leak|Convergence|Cancellation|CleanupAfterInjectedPanic|LimitListener|Idle|Downstream|ChildCleanup)'
test-migrations:
	$(GO) test -count=1 ./internal/store -run '^TestMigration12'
test-fixtures:
	$(GO) test -count=1 \
	  ./internal/phase0 ./internal/transition ./internal/gateway \
	  ./internal/anthropictransport ./internal/surface \
	  -run 'Test(ProbeGatewayItems1To12|ProbeRunAggregation|MarkerGolden|Anchor|Discovery|Summary|Relay|Adapter)'
secret-scan:
	./scripts/run-secret-scan.sh scan --repo "$$(pwd -P)"
	$(GO) test -count=1 ./internal/security -run '^Test(NoDebugSurface|SecretScannerContract)$$'
verify:
	$(MAKE) fmt-check
	$(MAKE) vet
	$(MAKE) test
	$(MAKE) test-race
	$(MAKE) test-repeat
	$(MAKE) test-leaks
	$(MAKE) test-migrations
	$(MAKE) test-fixtures
	$(MAKE) secret-scan
	git diff --check
```

`verify` must contain no arming variable, paid command, or formatting write.
The Make contract test compares these package lists, race flags, and counts
exactly. `test-repeat` deliberately executes every test in the named
concurrency-sensitive packages 50 times; no regex may silently omit a required
`Prepare`, `Switch`, `Bridge`, `Panic`, count, relay, trailer, metadata,
observer, SSE, idle, or downstream case.

Scan tracked repository content, fixtures, representative SQLite/WAL/SHM,
JSONL/Sentry payloads, controller-owned bounded child output before it is
zeroed, and generated test artifacts for
auth/token/key/signature/prompt canaries. Keep live acceptance out of Make.

**Step 3: Add compiling maintenance/preimage stubs and behavioral reds**

Declare compiling `internal/store` backup/restore, `internal/cli` data-command,
`internal/settingsbackup`, and `cmd/claude-settings-preimage` APIs that return
one fixed unavailable result. The shell script is a thin `set -euo pipefail`
argv-preserving `exec` wrapper around the Go command and contains no path,
digest, copy, rename, CAS, or recovery logic. Add the runbook, byte-exact
backup-manifest golden, byte-exact settings-recovery-manifest golden, and
protected Claude-settings fixture tests before implementing any copy or
restore behavior.

Add `TestClaudeSettingsPreimageCrashPrivacy` before the helper reads any real
fixture. Its subprocess matrix plants credential canaries and covers exact and
nonexact/repeated `GOTRACEBACK=none` re-exec markers, exec failure, panic,
runtime fatal, SIGQUIT, verified `RLIMIT_CORE=0`, fixed output, no stack/core,
and zero raw canary bytes. The compiling command stub must call Task 2's shared
bootstrap as the first statement of `main`, before argument parsing, stdin,
settings/backup access, or goroutines, and expose one fixed top-level panic
result.

Freeze the literal data CLI grammar:

```text
codex-proxy data backup  --data-dir <canonical-absolute-source> --output <canonical-absolute-new-backup-dir>
codex-proxy data restore --backup <canonical-absolute-backup-dir> --data-dir <canonical-absolute-absent-or-empty-target>
```

No positional aliases or inferred directories exist. Backup output must be
absent and outside `DATA_DIR`; its `0700` publication stage is created in the
output's already-existing canonical no-symlink parent so the final rename is
same-filesystem and atomic. Both commands use fixed value-free errors and exits:
2 `invalid_grammar`, 3 `unsafe_path_or_manifest`, 4 `data_dir_busy`
(stable-lock contention, a legacy open handle, or a source-inventory race), 5
`io_or_fsync_failure`, and 6 `preflight_unavailable`. Run:

```sh
mise exec -- go test ./internal/store ./internal/cli ./internal/settingsbackup \
  ./cmd/claude-settings-preimage ./internal/acceptance \
  -run 'Test(DataBackup|DataRestore|StoppedBackupRestoreContract|ClaudeSettingsPreimage|OperatorDocumentationContract)' -count=1
```

Expected red: the compiling maintenance API returns its fixed unavailable
result at the first backup assertion; the docs tests compile and no production
or global settings are touched.

**Step 4: Implement maintenance helpers and operator documentation**

Document one permanent base URL/custom header, unset API-key/token overrides,
gateway discovery, `/model`, native account switching in Claude Code, Codex
pins/aliases, handoff semantics, compatibility state, backup/restore, migration
12 forward-only rollback, logs/Sentry, readiness, startup ID, troubleshooting,
and exact no-Enterprise limitation. Add a test that extracts commands/paths and
rejects every automatic/live-test global-setting mutation or port 10001
acceptance while requiring the separately labeled manual migration/rollback.

Implement and document `codex-proxy data backup` and `codex-proxy data restore`.
Both acquire Task 15's exclusive data-directory lock and therefore fail with a
fixed error while a server or another maintenance operation holds it. Backup
walks the complete exact `DATA_DIR` under a no-follow relative-path grammar and
includes every directory (including empty ones) and present regular file—
including the primary database, WAL, SHM, keys, logs, and diagnostics—in a
same-parent `0700` temporary; symlinks and other file kinds fail closed. The
stable lock sidecar lives outside and is never archived. External proxy
configuration, Claude settings, and repository-embedded compatibility
artifacts are separate rollback domains and are never inserted into this
archive. Restore verifies every manifest entry before mutation, holds the same
stable sidecar lock from before target inspection through directory rename and
parent fsync, preserves modes, and atomically installs an absent/empty target.
It rejects symlinks, extra/missing/corrupt/partial entries, unknown manifest
versions or fields, and live or nonempty destinations.

Freeze backup v1 byte-for-byte in
`internal/store/testdata/backup_manifest_v1.json`. The published backup root
contains exactly `manifest.json` and `data/`; `manifest.json` is never an entry
and is a no-follow/link-count-one `0600` regular file; `data/` has the recorded
`source_root_mode` and is protected by the `0700` backup root. The UTF-8 JSON
is compact canonical JSON followed by exactly one LF, with root keys in this
order: `schema`, `version`, `source_schema_version`, `source_root_mode`,
`entry_count`, `total_file_bytes`, `tree_sha256`, `entries`. `schema` is
`codex-proxy-data-backup-v1` and `version` is integer `1`. Every entry is one
object whose keys are exactly `kind`, `segments_b64`, `mode` for a directory,
or those keys followed by `size`, `sha256` for a regular file. Modes are
unsigned permission bits, sizes/counts are nonnegative base-10 JSON integers,
and hashes are lowercase 64-character hex.

`segments_b64` is a nonempty array of raw-unpadded-base64url path segments.
Decoded segments are 1–255 bytes, are neither `.` nor `..`, and contain no
slash or NUL. Depth is at most 32 and the decoded relative path, including
separators, is at most 4096 bytes. Entries sort by decoded unsigned-byte
segment sequence, with a shorter equal prefix first. Exact decoded duplicates
are rejected. No Unicode normalization or case folding is invented; if the
target filesystem aliases two distinct byte names, no-follow `O_EXCL`
creation detects the collision and restore fails before publication. Restore
re-enumerates every staged directory and requires its exact raw-byte child-name
set to equal the decoded manifest before publication, catching normalization
of even a single name. The
archive limits are 100,000 entries, 32 MiB canonical manifest bytes, 16 GiB
per regular file, and 64 GiB total regular-file bytes. Overflow at any
addition is rejected.

`tree_sha256` is SHA-256 over this exact binary framing: ASCII
`codex-proxy-data-backup-v1` plus NUL; big-endian uint32 source schema version;
big-endian uint32 source-root permission bits; big-endian uint64 entry count;
big-endian uint64 total file bytes; then each sorted entry as one kind byte
(`0x44` directory or `0x46` file), big-endian uint16 segment count, for each
segment a big-endian uint16 length and the raw bytes, big-endian uint32 mode,
big-endian uint64 size (zero for directories), and 32 raw SHA-256 bytes (all
zero for directories). File hashes cover exact file bytes. Encoding rejects
values that do not fit the framing before hashing. Decode succeeds only when
re-encoding produces the identical manifest bytes, thereby rejecting missing,
unknown, reordered, duplicate, noncanonical, or trailing JSON. Golden,
round-trip, limit, duplicate, raw-name, Unicode/case-collision, path-confusion,
and malformed-manifest tests freeze this contract.

The sidecar is the sole liveness oracle only for lock-aware binaries. For the
first upgrade from any v1–11/non-locking binary, the runbook first terminates
and waits for the exact foreground/supervisor PID, proves the configured
listener is closed, and invokes `/usr/sbin/lsof -F0 --` followed by the
verified path list. The required primary DB is first `lstat`-verified as a
no-follow regular file; WAL and SHM are included only when each independently
exists and passes the same check. Capture is capped at 1 MiB per stream. A
canonical stdout stream is one or more newline-delimited records; every field
inside a record is one non-NUL/non-newline ASCII tag byte plus a payload and a
terminating NUL. A process record begins with `p` plus a nonempty decimal PID;
each following file record begins with `f`, contains exactly one `n` field
whose bytes exactly equal one verified argv path, and is associated with the
preceding process. Empty records, a file before a process, duplicate/missing
`n`, a path outside the verified argv set, invalid PID, embedded newline,
missing field NUL, missing record newline, or output overflow is malformed.
Status 0 with a canonical stream containing at least one file record is
`data_dir_busy`. Status 1 with empty stdout and empty stderr is clear. Status 0
with empty or malformed output, status 1 with any output, every other status, a
missing/unexecutable tool, or nonempty stderr is `preflight_unavailable`; no
best-effort fallback exists. Unsafe/missing required input paths remain
`unsafe_path_or_manifest`. The backup command
repeats this injected Darwin open-handle check after acquiring the sidecar and
immediately before its first source read. Fixtures freeze no handles, one and
many handles, absent optional sidecars, malformed and NUL-truncated output,
missing tool, permission denial, unexpected stderr, and every unexpected
status. A fixture holds SQLite/WAL open from a non-locking legacy child and
proves exit 4 before copying; lock-aware process barriers remain mandatory
thereafter.

Backup inspection never calls `store.Open`, `internal/cli.openStore`, a
write-capable SQLite DSN, or a write-capable PRAGMA. Neither source nor the
publication stage is ever opened by SQLite. After the sidecar and open-handle
preflight, backup captures canonical source inventory A, copies exact bytes to
the publication stage, captures source inventory B and publication inventory
P, and requires `A == B == P` before manifest creation. The inventory covers
the root and every directory and regular file—including DB, WAL, SHM, keys,
logs, and diagnostics—with raw path, kind, permission bits, size, and exact
SHA-256 for every file. Equality includes SHM presence and bytes; any addition,
removal, metadata change, copy mismatch, or content change discards the stage
and returns exit 4 `data_dir_busy`.

Only after `A == B == P`, create a separate disposable no-follow clone of P,
re-verify the clone inventory equals P, and read schema/ledger from that clone
through a read-only/query-only connection. Any SQLite-created or changed SHM
is confined to the disposable clone, which is never published and is removed
after its closed schema/ledger result is captured. Re-inventory P immediately
before manifest publication and again require exact P; neither side is ever
migrated. Tests include a staged-SHM mutation, short/torn copy, and source
A-to-B-to-A race whose before/after source inventories match but whose copied
bytes differ, and prove each is rejected. They also prove identical source
inventories, schema, and ledger before/after backup, byte-identical published
data, and that the prior fixture binary still opens the original immediately
afterward.

The runbook test creates a stopped temporary data directory containing a
version-11 SQLite database plus WAL/SHM, `0600` key files, and diagnostic/log
fixtures. It executes the literal commands, tests barriered
refusal against a running server and second maintenance process before/during/
after swap, verifies the canonical complete-directory manifest, proves the v12
directory is never given to the fixture prior-version opener, restores the
pre-v12 directory, and only then permits that opener. Corrupted, live, partial,
or domain-mixed backups fail before destination mutation.

Implement the filesystem protocol in `internal/settingsbackup` and expose only
this literal Go-command grammar through `cmd/claude-settings-preimage` and the
thin `scripts/claude-settings-preimage.sh` exec wrapper:

```text
capture         --settings <canonical-absolute-exact-file> --backup <canonical-absolute-new-0700-dir> --offline
abandon-capture --backup <same-canonical-absolute-output-path>
verify          --backup <canonical-absolute-backup-dir>
seal-current    --settings <same-canonical-absolute-exact-file> --backup <same-canonical-absolute-backup-dir> --offline
restore         --backup <same-canonical-absolute-backup-dir> --settings <same-canonical-absolute-exact-file> --offline
```

`cmd/claude-settings-preimage` invokes Task 2's shared pre-secret bootstrap as
the first statement of `main`: exact one-time traceback-none re-exec, verified
core limit zero, fixed SIGQUIT and panic boundaries, and no argument/file read
or goroutine first. Signal handling stops only after every settings/preimage
buffer is zeroed and every sensitive FD is closed. The thin shell wrapper
cannot bypass that entrypoint. Task 16 and the fresh Task-18 repetition run the
full credential-canary crash subprocess matrix.

Capture, seal, and restore are explicitly **offline maintenance**, not atomic
CAS against arbitrary same-user writers. Before any permanent settings edit or
rollback, the runbook requires the operator to exit all Claude Code sessions,
wait for their exact terminal/supervisor PIDs to terminate, close Claude login
UI and every editor that can write the file, and keep them stopped until the
helper returns. The mandatory `--offline` is an acknowledgement of that
precondition, not a lock claim. The helper additionally runs the same bounded
canonical `lsof -F0` parser against the existing settings file and its parent
at entry, immediately before each settings rename/unlink, and before success.
It does not invoke or parse `pgrep`, `ps`, command lines, or substring matches.
`backup.go` owns a platform-neutral injected process-inspector interface.
`process_darwin.go` alone implements it with a bounded `KERN_PROC_ALL` snapshot
(maximum 8192 unique positive PIDs), skips only its own verified PID, and uses
the kernel PID-to-executable-path API for same-uid processes. A PID is busy when
its exact short name is one of `claude`, `Claude`, `Claude Helper`,
`Claude Helper (GPU)`, `Claude Helper (Renderer)`, or
`Claude Helper (Plugin)`; its resolved executable equals the no-symlink
installed Claude CLI path; or its path has consecutive `Claude.app/Contents`
components and a basename in that same closed executable set. No argv is read
or retained. ESRCH for a vanished PID is skipped; snapshot overflow,
duplicate/invalid records, path-resolution failure for a same-uid live PID, or
any syscall error is `preflight_unavailable`. Any match is
`settings_writer_active`. The lsof parser may ignore only records for its own
verified PID and already-open parent/lock FDs, never another process.

`process_other.go` always returns fixed `preflight_unavailable`; the global
proxy remains portable, but this protected offline settings-mutation helper is
documented as Darwin-only in v1. No Darwin symbol leaks into platform-neutral
files. `process_darwin_test.go` owns the real subprocess/path matrix; ordinary
injected interface tests remain portable.

Real subprocess fixtures cover CLI Claude, every Claude.app/helper path, the
current helper and repository paths containing the word `claude`, unrelated
argv containing that word, malformed/overflow/syscall failures, and process
start/exit at every maintenance barrier. A writer started after
the final check violates the supported maintenance contract; the helper does
not claim it can preserve a noncooperating racing file. This one-time
migration/rollback stop does not affect provider switching in later active
conversations.

No expected digest/absence value is accepted from the shell or operator. The
protected backup stays outside the repository and data backup and has this
exact persistent layout: one `0700` directory containing `0600 backup.json`
and, only when the prior settings file existed, `0600 preimage.bin`. Both are
no-follow regular files with link count one. No other persistent entry is
accepted. Settings/preimage size is capped at 8 MiB, `backup.json` at 64 KiB,
and the canonical raw absolute settings path at 4096 bytes.

For a possibly absent settings leaf, "canonical absolute" means its
already-existing parent chain is opened component-by-component without
following symlinks, the parent FD's canonical absolute bytes are fixed, and
the final nonempty basename contains neither slash, NUL, `.` nor `..`; the leaf
must be absent or a no-follow regular link-count-one file. Backup output uses
the same parent rule and must be absent at capture publication. No operation
falls back to lexical cleaning or follows an alias when the leaf is absent.

Freeze `backup.json` with the six backup goldens in the Files list. It is
compact canonical UTF-8 JSON plus one LF, rejects unknown/missing/reordered or
trailing bytes by identical re-encoding, and has root keys exactly `schema`,
`version`, `state`, `settings_path_b64`, `prior`, `sealed_current`.
`schema` is `codex-proxy-claude-settings-backup-v1`; version is integer `1`;
state is `captured` or `sealed`; and the path is raw unpadded base64url. An
identity object has keys exactly `exists`, `device`, `inode`, `uid`, `gid`,
`mode`, `size`, `sha256`, `preimage`; all fields after `exists` are JSON null
when absent. For a present prior, every field is populated and `preimage` is
exactly `preimage.bin`; for a present sealed current, `preimage` is null.
`sealed_current` itself is null only in captured state. Numeric fields are
nonnegative base-10 integers, mode contains only permission bits, and SHA-256
is lowercase 64-hex. The `pp`, `pa`, `ap`, and `aa` golden suffixes mean prior
present/absent followed by sealed current present/absent.

Every operation that may read or mutate the settings path first acquires one
stable `0600` no-follow same-parent lock
`.codex-proxy-settings-path-lock-<S>`, where `S` is SHA-256 over
`codex-proxy-settings-path-lock-v1`, NUL, and only the raw canonical settings
path. Capture and seal then acquire the separate backup-path lock
`.codex-proxy-settings-backup-lock-<H>`, where `H` is SHA-256 over
`codex-proxy-settings-backup-lock-v1`, NUL, and the raw canonical backup path.
The immutable order is settings-path lock, recovery of any prior same-path
transaction, then requested backup-path lock; no code may acquire in reverse.
The path-lock file is a nonsecret persistent coordination sidecar and is the
only closed-name residue allowed after success.

While holding the path lock and before its first settings read, capture,
seal-current, and restore enumerate the entire
`.codex-proxy-settings-restore-<S>-*` namespace in the settings parent. Zero
transactions permits the requested operation. Exactly one canonical manifest
causes deterministic recovery of that transaction before the requested backup
is considered. The helper takes the backup path/digest from that manifest,
acquires that transaction's backup lock, recomputes every filename/digest, and
finishes it even when the new command named a different backup. Multiple
authoritative manifests, malformed/mismatched authoritative identity, or an
unknown prefixed entry fails closed before settings capture/seal or another
restore starts, subject only to the trusted-scratch recovery rules below.
Tests cover capture and seal at every restore barrier plus a
crashed backup-A restore followed by capture, seal, and backup-B restore; no
transient absence/quarantine may be captured and recovery leaves no old
secret-bearing artifact.

Freeze one non-authoritative **trusted scratch** class. Under the already-held
stable locks, it is recognized solely by its exact domain-derived closed name,
lookup/open relative to the verified parent FD, current uid, required `0700`
directory or `0600` regular-file mode, link count one, same device, and an inode
distinct from every authoritative/destination object. Its bytes may be empty,
short, or noncanonical and are never parsed before removal. Only the partial
capture sibling, `backup.json.seal-v1.tmp`, and recovery `.json.next` are in
this class. Recovery `.temp` joins it only while a canonical durable `intent`
manifest records temp null and no settings/quarantine mutation has occurred;
after `prepared` it is authoritative. Settings, `backup.json`, `preimage.bin`,
recovery `.json`, prepared `.temp`, and `.quarantine` never are. Removing trusted scratch uses only
no-follow relative traversal over its closed allowed child-name/type set,
unlinks it, and fsyncs its parent. Wrong ownership/mode/type/link/name or any
unknown child remains a hard stop.

Capture records the exact path and prior identity, owner/mode/digest, and full
preimage without printing values. Under both locks it builds the deterministic `0700` sibling
`.codex-proxy-settings-capture-<H>`, fsyncs content/directory, atomically
renames it to the required-absent output, and fsyncs the parent. A rerun
converges a structurally valid same-identity stage/publication; a partial
trusted-scratch stage is removed and parent-fsynced before a clean restart.
`abandon-capture` performs only that same verified removal. Symlink, hard-link,
unknown-file, collision, path mismatch, or ambiguous authoritative stage fails
closed. Capture kill/restart tests cover every file/manifest open, partial
write, fsync, rename, and parent-fsync boundary.

Only after command-scoped native/Pro acceptance may the runbook describe a
manual permanent edit; immediately afterward it requires `seal-current`.
While holding the path lock and then its backup lock, seal performs a fresh no-follow read of the exact
settings path and writes a canonical sealed manifest to fixed `0600`
`backup.json.seal-v1.tmp` with O_EXCL, fsyncs/revalidates it, atomically replaces
`backup.json`, and fsyncs the backup directory. A retry removes only a validated
trusted-scratch leftover temp without parsing its partial bytes; an already
sealed manifest is idempotent only when the current
identity still matches, otherwise it fails. `verify` rejects captured state
for restore, unknown/transient files, bad modes/links/owners/digests, and every
noncanonical variant. Restore consumes only the sealed identity as its CAS
expectation and reinstates exact prior bytes or prior absence, including the
captured uid/gid/mode. It never infers defaults or touches Claude credentials.

Restore holds the shared settings-path lock and the referenced backup lock.
For a transaction, `<R>` is SHA-256 over
`codex-proxy-settings-restore-v1`, NUL, raw settings path, NUL, and the sealed
`backup.json` digest. Its closed names are
`.codex-proxy-settings-restore-<S>-<R>.json`, `.json.next`, `.temp`, and
`.quarantine`. Every created file is `0600`, O_EXCL/no-follow, link count one,
same-filesystem, and bounded by the settings/manifest limits above. The
canonical recovery manifest is compact JSON plus LF with root keys exactly
`schema`, `version`, `phase`, `backup_path_b64`,
`backup_manifest_sha256`, `settings_path_b64`, `prior`, `sealed_current`,
`temp`, `quarantine`; schema is
`codex-proxy-claude-settings-recovery-v1`, version is `1`, and phase is one of
`intent`, `prepared`, `current_quarantined`, or `prior_published`. The encoded
backup path is canonical, absolute, bounded to 4096 raw bytes, and lets a later
command recover backup A while it was invoked with backup B. Identity objects
use the same fixed schema; temp/quarantine are null when inapplicable. Atomic
phase advance always writes/fsyncs `.json.next`, renames it over `.json`, and
fsyncs the parent. The nine recovery goldens freeze every persisted
matrix/phase; prior-absent/current-absent deliberately has no recovery file.

Reconcile `.json.next` before classifying the namespace. With no `.json`, a
sole canonical complete `intent` next-file is promoted and parent-fsynced only
when settings still matches `sealed_current` and no `.temp`/quarantine or other
mutation exists. A partial/noncanonical trusted-scratch next-file is unlinked
and parent-fsynced only when `.json`, `.temp`, and quarantine are all absent;
the intent-before-temp invariant then proves the helper could not yet have
mutated settings, so its unreadable bytes are unnecessary. Any other standalone
next-file is ambiguous and fails closed. With canonical `.json`, a canonical
next-file may be promoted only when it is the exact legal successor and
observed temp/quarantine/settings identities match that successor. Otherwise,
a trusted-scratch partial or stale legal-next file is removed and rebuilt from
the durable manifest plus observed identities; conflicting authoritative
objects fail closed. Kill/restart tests cover every initial and later next-file
open, partial write, file fsync, rename, and parent fsync, and require a
subsequent capture, seal, or cross-backup restore to converge with zero scratch.

Implement and test this exact restore matrix:

1. Prior present/current present: durably publish `intent` with the protected
   backup path/digest and no temp; build/fsync/revalidate `.temp` with captured
   bytes, uid/gid/mode; advance `prepared`; rerun the offline-writer check and
   CAS-revalidate current; rename it to `.quarantine` and fsync parent; advance
   `current_quarantined`; rename temp to settings and fsync parent; advance
   `prior_published`.
2. Prior present/current absent: publish `intent`; build and verify the same
   temp; advance `prepared`; rerun the offline-writer check and CAS-revalidate
   absence; publish temp with no-replace semantics and fsync parent; advance
   `prior_published`; no quarantine is created.
3. Prior absent/current present: create no temp; publish `intent`;
   rerun the offline-writer check and CAS-revalidate current; rename it to
   quarantine and fsync parent; advance
   `current_quarantined`; require the settings path to remain absent.
4. Prior absent/current absent: rerun the offline-writer check,
   CAS-revalidate absence, and return success with no temp, quarantine,
   recovery manifest, rename, or unlink.

The recovery manifest is durable before temp creation or the first settings/
quarantine rename. Once it exists, any later command for the same settings
path recovers it before new work and deterministically rolls forward to exact
prior state using its recorded backup path. A crash gap between filesystem
mutation and phase advance is recognized only by the recorded inode/mode/size/
digest identities. Before any mutation, a CAS/offline-precondition mismatch
removes only validated scratch and leaves the current file untouched. After
prior state is durable, cleanup unlinks any remaining temp and
credential-bearing quarantine, fsyncs the parent, unlinks the recovery
manifest, fsyncs again, and zeroes buffers; successful return requires zero
secret-bearing transaction artifacts. The stable nonsecret path-lock sidecar
remains. No secure-erase guarantee is claimed for filesystem media. Any
unexpected identity after mutation fails closed and retains recovery intent.
O_NOFOLLOW/O_EXCL, identity revalidation, publication, quarantine, CAS,
convergence, and fsync live only in Go; the shell cannot bypass them. Tests
cover all four matrices, all nine golden states, captured owner/mode
restoration, offline-precondition failures at barriers immediately before and
after every publish/quarantine operation, capture/seal/restore cross-backup
serialization, every crash/fault boundary, and zero secret-bearing residuals
without reading the user's real settings. They do not claim support for a
Claude/login/editor process started in violation of the offline runbook.

```sh
mise exec -- go test ./internal/store ./internal/cli ./internal/settingsbackup \
  ./cmd/claude-settings-preimage ./internal/acceptance \
  -run 'Test(DataBackup|DataRestore|StoppedBackupRestoreContract|ClaudeSettingsPreimage|ClaudeSettingsPreimageCrashPrivacy|OperatorDocumentationContract)' -count=1
mise exec -- go test -race ./internal/store ./internal/cli \
  ./internal/settingsbackup ./cmd/claude-settings-preimage ./internal/acceptance \
  -run 'Test(DataBackup|DataRestore|StoppedBackupRestoreContract|ClaudeSettingsPreimage)' -count=20
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 mise exec -- go build \
  ./internal/settingsbackup ./cmd/claude-settings-preimage
```

**Step 5: Verify and commit**

```sh
make fmt-check
make vet
make test
make test-migrations
make test-fixtures
make secret-scan
git diff --check
scripts/stage-exact.sh --task 16
git commit -m "docs: add gateway verification and operations"
```

---

## Task 17: Build and hermetically prove the isolated acceptance harness

**Files:**

- Create: `internal/acceptance/gateway_controller.go`
- Create: `internal/acceptance/gateway_controller_test.go`
- Create: `internal/acceptance/gateway_live_test.go`
- Create: `internal/acceptance/live_testmain_test.go`
- Create: `internal/acceptance/claude_pty_unix.go`
- Create: `internal/acceptance/claude_pty_unix_test.go`
- Create: `internal/acceptance/live_surface_guard_test.go`
- Create: `internal/acceptance/live_evidence.go`
- Create: `internal/acceptance/live_evidence_test.go`
- Create: `cmd/gateway-acceptance/main.go`
- Create: `cmd/gateway-acceptance/main_test.go`
- Modify: `internal/security/bootstrap_unix.go`
- Modify: `internal/security/bootstrap_test.go`
- Create: `scripts/run-live-acceptance.sh`
- Modify: `internal/acceptance/live_test.go`
- Modify: `internal/acceptance/live_guard_test.go`
- Modify: `internal/acceptance/controller.go`
- Modify: `internal/acceptance/scenarios.go`
- Create: `internal/acceptance/scenarios_test.go`
- Modify: `internal/acceptance/controller_test.go`
- Modify: `internal/acceptance/failures_test.go`
- Modify: `internal/acceptance/ledger.go`
- Modify: `internal/acceptance/ledger_test.go`
- Modify: `internal/acceptance/README.md`

**Step 1: Add red guard and live-surface tests**

First add compiling gateway-controller and PTY-driver stubs that fail with one
fixed unsupported result. Then cover free loopback non-10001 port, two fresh
`0700` directories, Pro-only
config, hard-pinned Pro aliases, no bare overflow, startup-ID handshake,
no-refresh executor, JWT lifetime, source-auth immutability, child cleanup,
bounded attempts/output, command-scoped environment, and no global settings.
Add subprocess canaries proving the live-tagged test binary and the
`gateway-acceptance sanitize-test-output` process each complete the shared
pre-secret bootstrap before auth-file/stdin reads, goroutines, or controller
work: one-time `GOTRACEBACK=none` re-exec, fixed panic/fatal/SIGQUIT output,
verified `RLIMIT_CORE=0`, no stack, no core, and zero raw canary bytes. Package
initializers remain side-effect-free and never touch sensitive inputs before
`TestMain`/`main`.
An ordinary-build AST/configuration scan must enumerate every live-tagged test,
route selector, auth input, and arming variable and reject any executable
Enterprise route/auth path, bare overflow selector, or port 10001. Historical
Enterprise scenarios may remain only as hermetic fixture tests with no live
entry point or credential reader; historical runnable commands move to clearly
non-executable audit prose. Add a compiling canonical live-evidence API and
command grammar whose initial fixed result is unsupported.

```sh
mise exec -- go test ./internal/acceptance \
  -run 'Test(GatewayAcceptanceGuards|LiveSurfaceHasNoEnterpriseOrOverflow|ClaudePTY|LiveEvidence|LiveCrashPrivacy)' -count=1
mise exec -- go test ./internal/acceptance ./cmd/gateway-acceptance \
  -run 'Test(LiveEvidence|SanitizerCrashPrivacy)' -count=1
```

Expected red: the old live test still exposes Enterprise/overflow and the
compiling isolated-controller stub returns its fixed unsupported result; the
dedicated evidence command reaches its own fixed unsupported result.

**Step 2: Implement the sole live entry point**

The `liveacceptance`-tagged `TestMain` invokes Task 2's shared pre-secret
bootstrap as its first statement, before `m.Run`, auth/source access, stdin,
filesystem/network work, or goroutines, and explicitly stops signal handling
only after sensitive cleanup. `cmd/gateway-acceptance` invokes the same
bootstrap as the first statement of `main`, before subcommand parsing or the
sanitizer reads raw stdin. Both processes perform the one-time traceback-none
re-exec, set and verify core limit zero, install the fixed SIGQUIT behavior, and
use the same fixed top-level panic boundary. Build-tag/static tests prove no
package initializer can read auth/stdin or start work before those entrypoints.

`TestGatewayLiveAcceptance` is unreachable without the `liveacceptance` build
tag and exact `CODEX_PROXY_GATEWAY_ACCEPTANCE=1`. The controller never imports
or reads the Enterprise auth path, rejects Enterprise/bare aliases before
spawn, creates/revokes its ephemeral key internally, and replaces—not coexists
with—the old Enterprise live dispatch. Before removing either live directory,
it stops and reaps children, scans both complete data trees (including
SQLite/WAL/SHM, JSONL and Sentry artifacts) plus the bounded in-memory child
output for planted canaries and real auth/token/key/signature grammars, returns
only a closed pass/fail classification, then zeroes buffers and deletes the
directories. Canary tests prove scanning precedes cleanup and that any detected
secret fails acceptance while retaining only sanitized failure evidence.

Implement the separate live-evidence lifecycle used only by the guarded
controller. `scripts/run-live-acceptance.sh capture` starts with `set -euo
pipefail`, creates a `0700`
`/private/tmp/codex-proxy-live-evidence.<six-safe-chars>`
stage plus a separate `0700` executable stage, and installs cleanup traps
immediately. Before arming or reading auth, it compiles the tagged acceptance
test binary with `go test -c`, the sanitizer, and `cmd/secret-scan` with
`go build`, verifies all three as owner-only regular files in that executable
stage, records the scanner path/inode/digest in the closed evidence control
state, and then runs the first two
binaries directly. No `go test`, `go run`, `mise`, shell parser, or other
unbootstrapped process sits between the test binary's stderr and the sanitizer's
stdin. The tagged test receives the evidence stage path in a nonsecret
command-scoped variable. Only after all data-tree
and in-memory secret scans pass may the controller write one `0600`
content-addressed evidence record containing a closed schema of scenario
booleans, model IDs, build identity, counts, and digests—never provider,
terminal, prompt, credential, error, or free-form bytes. The wrapper prints
only the validated stage path on success. Pre-publication failure discards the
stage after child cleanup; a complete stage is retained for Task 19.

`cmd/gateway-acceptance live-evidence
verify|append|rollback-append|abandon|finalize` uses no-follow regular-file
checks, canonical JSON/digests, O_EXCL temporary publication, fsync and
idempotency. Append stores the destination's verified prior length/digest and
writes only the closed record to `docs/PHASE0-GO-NO-GO.md` through an atomic
same-directory temp. `rollback-append` is permitted only while uncommitted and
only when the current file is exactly the verified prior prefix plus this
stage's record; it atomically restores the prefix after fsync. `abandon`
deletes only a verified stage with no active append (or after rollback).
Finalize resolves the supplied commit and its parent, proves the parent tree's
document matches the stored prior bytes and the commit tree contains exactly
that prefix plus this canonical record, and rejects unrelated/wrong commits
before deleting the stage. Canary and injected-fault tests cover every write/
fsync/rename/append/rollback/abandon/finalize boundary and prove no cleanup
precedes required scans.

The wrapper's sole paid subprocess is literally, after the unarmed compile and
path/mode verification set `gateway_live_test_bin` and
`gateway_sanitizer_bin`:

```sh
CODEX_PROXY_GATEWAY_ACCEPTANCE=1 \
CODEX_PROXY_PRO_AUTH_FILE="$gateway_auth_file" \
CODEX_PROXY_LIVE_EVIDENCE_STAGE="$gateway_live_stage_dir" \
GOTRACEBACK=none "$gateway_live_test_bin" \
  -test.run '^TestGatewayLiveAcceptance$' -test.count=1 -test.timeout=45m 2>&1 | \
GOTRACEBACK=none "$gateway_sanitizer_bin" sanitize-test-output >&2
```

Its shell contract test rejects any additional tagged test, Enterprise path,
overflow alias, port 10001, unsafe Claude flag, missing phase-aware trap, or a
paid pipeline containing `go test`, `go run`, `mise`, or an unverified binary.
With `pipefail`, the bounded streaming sanitizer preserves failure status,
emits only closed test-state codes, never persists raw output, and fails on
overflow or an unrecognized line; raw panic/provider/terminal bytes are never
printed. Cleanup reaps the live test, waits for the sanitizer, scans/zeroes any
bounded buffer, and removes the test/sanitizer executables only after their
secret checks. The verified scanner and executable-stage identity remain
closed and retained for Task 19; live-evidence abandon/finalize removes them
only after the last direct scan. Pre-publication failure removes all three.

**Step 3: Drive the real Claude Code harness safely**

Use the bounded PTY driver to launch plain interactive `claude`, which preserves
the installed Claude subscription OAuth/keychain flow, issue real `/model`
commands inside one stable session, and approve only the single synthetic tool
action confined to the temporary workspace. Reuse Task 3's single
`internal/claudecli` validator; do not introduce a second help fixture or flag
parser. Both Phase 0 and acceptance guards reject `--bare`,
`--dangerously-skip-permissions`, `ANTHROPIC_API_KEY`, and
`ANTHROPIC_AUTH_TOKEN`; a CLI semantic change fails before live use. Test PTY
timeout, prompt mismatch, bounded capture, child crash, cancellation, and
process-group cleanup with fake children; terminal content is never persisted.
The acceptance launcher reuses Task 3's exact closed environment builder so
the base URL, custom local-auth header, and discovery flag cannot drift between
Phase 0 and final evidence.
Exercise the same `runGatewayAcceptance` function used by the tagged test with
fully injected fake launcher/providers/filesystem and assert package `init`
performs no network, auth-file, subprocess, or filesystem work.

**Step 4: Verify and commit**

```sh
mise exec -- go test -race ./internal/acceptance -count=20
mise exec -- go test ./internal/acceptance ./cmd/gateway-acceptance \
  -run 'Test(LiveEvidence|SanitizerCrashPrivacy)' -count=1
env -u CODEX_PROXY_GATEWAY_ACCEPTANCE mise exec -- go test \
  -tags=liveacceptance ./internal/acceptance \
  -run 'TestLiveCrashPrivacy' -count=20
mise exec -- go test ./cmd/gateway-acceptance -count=1
env -u CODEX_PROXY_GATEWAY_ACCEPTANCE mise exec -- go test \
  -tags=liveacceptance ./internal/acceptance -run '^$' -count=1
scripts/run-secret-scan.sh scan --repo "$gateway_repo_root"
git diff --check
scripts/stage-exact.sh --task 17
git commit -m "test: isolate the native and Pro acceptance harness"
```

No live inference occurs in this task.

---

## Task 18: Run the deterministic completion oracle

No production changes may be made merely to suppress a flaky result. Diagnose
every failure, add the smallest reproducer, fix under TDD, and restart this
task from the first command after any code change.

**Step 1: Uncached format, static, unit, and fixture checks**

```sh
mise exec -- go clean -testcache
make fmt-check
make vet
make test
make test-migrations
make test-fixtures
env -u CODEX_PROXY_GATEWAY_ACCEPTANCE mise exec -- go test \
  -tags=liveacceptance ./internal/acceptance -run '^$' -count=1
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 mise exec -- go build \
  ./internal/settingsbackup ./cmd/claude-settings-preimage
```

**Step 2: Race, repeat, leak, allocation, and crash checks**

```sh
make test-race
make test-repeat
make test-leaks
mise exec -- go test -race ./internal/store ./internal/cli ./internal/acceptance \
  -run 'Test(Migration12Concurrent|DataDirLock|DataBackup|DataRestore|StoppedBackupRestoreContract)' -count=20
mise exec -- go test -race ./internal/settingsbackup ./cmd/claude-settings-preimage -count=20
env -u CODEX_PROXY_GATEWAY_ACCEPTANCE mise exec -- go test -race \
  -tags=liveacceptance ./internal/acceptance ./cmd/gateway-acceptance \
  -skip '^TestGatewayLiveAcceptance$' -count=20
mise exec -- go test -race ./internal/security ./cmd/secret-scan -count=20
```

Required evidence includes transition/gateway/transport concurrency 50 times,
listener/cancellation/goroutine/FD convergence 20 times, all migration fault
points, all four settings present/absent recovery matrices, acceptance
PTY/controller/evidence cleanup, maximum-body/scanner/metadata allocation
bounds, bootstrapped live-artifact scanner crashes, and crash subprocesses. Any code or review-fix edit restarts Task 18 at
Step 1, so these fresh repetitions cannot be satisfied by Task 16/17 history.

**Step 3: Security and repository hygiene**

```sh
make secret-scan
git diff --check
git status --short
mise exec -- go test ./internal/security -run '^TestFrozenMultiProviderInputs$' -count=1
make verify
```

Expected: only intentional committed changes, no ignored sensitive capture in
the repository, no live inference, and all non-live targets green from fresh
evidence.

**Step 4: Independent code review**

Dispatch separate protocol/security, state/concurrency, and storage/operations
reviews against the frozen spec and this plan. Fix every Blocker/Major and every
actionable Minor; rerun the complete oracle after the last edit.

**Step 5: Require a clean deterministic checkpoint**

```sh
test -z "$(git status --porcelain)"
```

If review requires a change, add a focused red reproducer, modify only its task-
owned files, stage them through `scripts/stage-exact.sh --task fix-<owner-task>`
using the helper's closed remediation map, make one scoped `fix:` commit, and
restart Task 18 at Step 1. Every task that changes files must have a scoped
local commit; this evidence-only task ends at the clean-tree gate and creates
no empty checkpoint commit. Do not push.

---

## Task 19: Run isolated live Pro/native acceptance

This task performs only the reviewed live operation and sanitized evidence
publication; it changes no code or configuration. All harness code was reviewed in Tasks 17–18.
Any code/test/config change returns execution to Task 18 before another live
attempt.

**Files:**

- Append only sanitized evidence to: `docs/PHASE0-GO-NO-GO.md`

**Step 1: Re-run the non-live guard immediately before arming**

```sh
mise exec -- go test ./internal/security -run '^TestFrozenMultiProviderInputs$' -count=1
env -u CODEX_PROXY_GATEWAY_ACCEPTANCE mise exec -- go test \
  -tags=liveacceptance ./internal/acceptance -run '^$' -count=1
mise exec -- go test ./internal/acceptance \
  -run 'Test(GatewayAcceptanceGuards|LiveSurfaceHasNoEnterpriseOrOverflow)' -count=1
```

**Step 2: Run the approved live evidence once**

Use exactly this bounded wrapper command; the auth path is nonsecret, while all
actual credentials stay inside the source file/Claude process. The reviewed
wrapper internally executes the sole tagged test with the exact arming value
and a 45-minute timeout, and stdout returns only the live-evidence stage path:

```sh
gateway_live_stage_dir="$(scripts/run-live-acceptance.sh capture \
  --pro-auth-file /Users/ppatel/.codex/auth.json)"
```

Required evidence is:

1. Native Claude discovery and streaming completion.
2. Codex Pro discovery and streaming completion.
3. Claude-to-Codex-to-Claude switch in one conversation.
4. A real tool-use/tool-result continuation across a boundary.
5. Exact Codex effort/service-tier mapping.
6. Correct `/context` and count behavior with handoff overhead.
7. Recognizable unmodified native Anthropic error.
8. No secret in repository, fixtures, SQLite, logs, Sentry, or captured output.

Any failure is reproduced hermetically or on Pro before one targeted retry.
There is no Enterprise retry because Enterprise inference is forbidden.

**Step 3: Re-run final checks and commit sanitized evidence**

Run the complete oracle and stage scan before mutating the append-only evidence
document:

```sh
mise exec -- go run ./cmd/gateway-acceptance live-evidence verify \
  --stage "$gateway_live_stage_dir"
scripts/run-live-acceptance.sh secret-scan \
  --stage "$gateway_live_stage_dir" --repo "$gateway_repo_root"
make secret-scan
make verify
git diff --check
test -z "$(git status --porcelain)"
```

Then append, scan the exact post-append state, and commit:

```sh
mise exec -- go run ./cmd/gateway-acceptance live-evidence append \
  --stage "$gateway_live_stage_dir" \
  --dest docs/PHASE0-GO-NO-GO.md
scripts/run-live-acceptance.sh secret-scan \
  --stage "$gateway_live_stage_dir" --repo "$gateway_repo_root"
mise exec -- go test ./internal/acceptance ./cmd/gateway-acceptance \
  -run 'TestLiveEvidence' -count=1
git diff --check
git status --short
scripts/stage-exact.sh --task 19
git commit -m "test: validate native and Pro gateway acceptance"
gateway_live_evidence_commit="$(git rev-parse HEAD)"
mise exec -- go run ./cmd/gateway-acceptance live-evidence finalize \
  --stage "$gateway_live_stage_dir" \
  --evidence-commit "$gateway_live_evidence_commit"
unset gateway_live_stage_dir gateway_live_evidence_commit
```

If any command after append and before the evidence commit fails, recover only
this uncommitted append and then abandon the verified stage:

```sh
scripts/stage-exact.sh --unstage-task 19
mise exec -- go run ./cmd/gateway-acceptance live-evidence rollback-append \
  --stage "$gateway_live_stage_dir" \
  --dest docs/PHASE0-GO-NO-GO.md
mise exec -- go run ./cmd/gateway-acceptance live-evidence abandon \
  --stage "$gateway_live_stage_dir"
unset gateway_live_stage_dir
git diff --check
test -z "$(git status --porcelain)"
```

Voluntary abandonment before append runs only `live-evidence abandon` and the
same clean-tree check. Wrong/unrelated commit hashes, interruption after append,
and post-append validation failure are explicit hermetic Task-17 tests.

Do not push.

## Task 0 fix-round contract freeze

Before review, a controller-produced stage under physical `/private/tmp` is
structurally valid but unapproved and has only verify/discard authority.
Installation begins only after the fixed approval ledger and Git commit bind
its identity/digests; same-user compromise is outside this local threat model.
Revalidate path, owner, mode, link count, held FDs, device/inode, and bytes at
every boundary. The pre-review stage contains exactly `stage.json`,
`prior-inventory.json`, `state.json`, and content-addressed fixture/record.
`stage.json` is canonical JSON plus LF, ascending keys
`evidence_prefix_length`, `evidence_prefix_sha256`, `fixture_sha256`,
`operation`, `prior_inventory_sha256`, `record_sha256`, `schema`, `stage_id`,
`state_sha256`, schema `codex-proxy/phase0-stage/v1`, a 32-lowercase-hex stage
ID, and operation `install|reprobe`. Reprobe is `legacy-compat-reprobe` and
requires a pre-cutoff epoch1 source. The non-versioned stable lock is no-follow
regular `0600` `codex-proxy-phase0.lock` inside the canonical absolute Git dir,
opened relative to a verified directory FD and held through fsync.

The machine ledger is `docs/superpowers/reviews/2026-09-18-phase0-approvals.jsonl`.
Each canonical JSON+LF record rejects unknown, missing, duplicate, reordered,
or trailing fields. Task 3R creates prelive `protocol-security`/`approved`
`codex-proxy/phase0-approval/v1` data with ascending `kind`, `reviewer`,
`result`, `rubric_sha256`, `schema`, `task3_commit`; Task 4 appends matching
approved stage values for `evidence_prefix_length`, `evidence_prefix_sha256`,
`fixture_sha256`, `kind`, `prior_inventory_sha256`, `record_sha256`, `result`,
`reviewer`, `rubric_sha256`, `schema`, `stage_id`, `stage_manifest_sha256`,
`state_sha256`, `task3_commit`. Installer/finalizer require its matching final
stage record after the matching prelive record. Evidence is exact LF +
`<!-- codex-proxy-phase0-evidence-v1 ` + canonical object + ` -->` + LF,
with ascending `approved`, `approval_commit`, `claude_code_build`,
`fixture_sha256`, `native_model_ids`, `record_sha256`, `schema`, `stage_id`,
`state_sha256` and schema `codex-proxy/phase0-evidence/v1`.

---

## Requirement-to-test traceability

| Spec section | Primary tasks | Completion evidence |
|---|---|---|
| 1–3 Purpose, decisions, scope | 0, 16 | Frozen hash/owner-decision test; docs contract |
| 4 Architecture/boundaries | 5, 11, 12, 15 | Compile assertions; import-DAG test; composition tests |
| 5 Endpoints/routing | 9, 12 | Endpoint, dispatch, pin-bypass, exact alias tests |
| 6 Authentication/isolation | 8, 10, 11 | Header matrix, local-auth, cross-provider credential negatives |
| 7 Native transport | 10 | Raw relay, headers/trailers, timeout, cancellation, leak tests |
| 8 Model discovery | 9, 12 | Registry lifetime plus merged/local-only exact goldens |
| 9 Token/context profiles | 9, 12–14, 19 | Selection/count projection purity and live `/context` evidence |
| 10 Semantic handoff | 1, 4, 11, 13, 14 | Phase 0, summary, mutation, state/race/tool-loop tests |
| 11 Config/resources/readiness | 2, 8, 10, 15 | Exact 509.9765625 MiB computation, admission, health/readiness |
| 12 Persistence/metering | 6, 7, 11, 14–15 | Versions 1–11 migration, real provider/handoff rows, retention |
| 13 Diagnostics/privacy | 2–4, 7–8, 15–18 | Crash/SIGQUIT, Sentry/log schemas, pre-live and final secret corpus |
| 14 Error behavior | 8, 10–14 | Status/error goldens and pre/post-commit state tests |
| 15 Verification | 3, 4, 16–19 | Phase 0, guarded harness, non-live oracle, isolated live acceptance |
| 16 Rollout/rollback | 6, 16 | Migration failure/restore tests and operator runbook |
| 17 Implementation contracts | 5, 11–15 | Interface assertions, DAG, ownership, primary composition |
| 18 Completion criteria | 18, 19 | Fresh deterministic and isolated live evidence |

## Final completion gate

Implementation is complete only when every task that changes files has one or
more scoped local commits, evidence-only Task 18 ends clean without an empty
commit, all deterministic checks pass uncached, all three independent final
code-review lanes have zero unresolved actionable findings, Phase 0 and final
isolated live acceptance pass, both pinned Codex routes remain regression-clean
by fixtures, native and Pro switching/tool continuation work, Enterprise
inference count is zero, source auth is unchanged, no secret is found, and the
branch is not pushed.

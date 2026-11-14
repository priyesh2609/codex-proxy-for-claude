# Phase 0 pre-live execution review

Status: pending independent review. This skeleton grants no live-run or
installation approval.

Task 3R alone appends the reviewed commit, reviewer identity, rubric, and
sanitized zero-finding result after an independent protocol/security review.
The approval ledger is not created by Task 3.

Task 1's valid five-entry stage without an approval control record is logically
review-pending and verify/discard-only. There is no additional review-pending
file or schema, and capture alone grants no installation authority.

Required review scope: installed-help and command validation; owned-key pipe and
launcher environment; source-auth identity/lifetime/no-refresh guards; native
and Pro isolation; bounded PTY and process-group cleanup; all twelve protocol
classifications; closed stage publication/discard/recovery; prebuilt scanner
binding, direct invocation, crash privacy, and shell cleanup boundaries.

Recovery boundary to review: an uncertain guardian leaves its canonical
same-inode scanner binding and owned phase directories in place. Automatic
`run-phase0.sh recover --stage <physical-stage>` is restricted to an empty,
noninstallable capture stage with matching bound identities; an absent,
substituted, or unverifiable active guardian requires manual recovery without
signaling an unverified process. Published stages remain Task 1 lifecycle-only.

Operator-environment boundary to review: plain interactive Claude retains the
minimum normal HOME/keychain environment for saved OAuth. Silent user-owned
startup hooks/plugins are outside the proxy's same-user threat boundary; the
controller cannot prove they are absent. It must add no hook/plugin/permission
or settings overrides, must reject observable unexpected startup/permission
activity, and must never delete user-owned session or global-setting state.

## Task 3 storage/lifecycle findings and remediation

An independent storage/lifecycle review of commit `5be015b` (the original
Task 3 implementation) found two Important blockers before this checkpoint
could proceed:

1. Pathname-racy phase-directory deletion — `probeOwnership.remove` validated
   a directory then called `os.RemoveAll` by pathname, letting a same-user
   rename/substitution race delete a replacement directory while the original
   credential-bearing tree survived elsewhere.
2. Scanner binding and teardown crash ambiguity — the binding
   publish/teardown mechanism left unjournaled crash states that could not be
   distinguished from a legitimate historical unbound stage.

Both were fixed and independently re-reviewed:

- `62cad0f` "fix: harden phase zero cleanup recovery" — FD-relative bounded
  directory destruction (`internal/phase0/probe_process.go`) and a full R24
  durable scanner lifecycle journal (`internal/security/scanner.go`, states
  preparing → bound → scan_passed → stage_removed → scanner_tombstoned →
  terminal removal), wired into `internal/phase0/command.go` and
  `scripts/run-phase0.sh`.
- `1eea363` "fix: require a durably bound scanner journal before Task 3 stage
  publication" — closes a gap found in self-review: `emitProbeStage` did not
  actually enforce R24's requirement that stage.json can only be published
  while the journal is durably bound.

## Independent pre-live reviews of `1eea363`

Two fresh, independent read-only reviewers (no prior involvement in
implementing the fixes) each reviewed the full diff from `5be015b` to
`1eea363` against the required scope above, hand-traced the FD-relative
substitution race and the journal's crash-recovery paths, and independently
executed the test suite (including `-race` and the count=20 scanner-privacy
gate) rather than trusting commit messages.

**Storage/lifecycle-focused reviewer — zero Critical/Important findings.**
Confirmed FD-relative destruction is substitution-proof, the R24 journal's
transitions are fsync-ordered and replayable at every fault boundary, binding
reconciliation rejects forged/mismatched crash shapes, the historical
Task 1 fallback stays narrow, and the new `emitProbeStage` gate is
structurally unbypassable (only writer of stage.json in the package). Four
Minor, non-blocking style notes recorded for later cleanup (a cosmetic no-op,
an inherent-to-POSIX TOCTOU window with no data-leak consequence, one
path-based directory read that could be made FD-relative for consistency,
and a suggestion to make the shell wrapper's journal cleanup independently
validate rather than trust the preceding directory removal).

**Protocol/security-focused reviewer — zero Critical/Important findings.**
Confirmed the two fix commits touch only the storage/lifecycle surface they
claim (verified via `git diff` that the 12-item probe-classification logic,
source-auth handling, the no-refresh executor, the secret-scanner
entrypoint, and the launcher/PTY-guardian process model are byte-identical
to the already-clean baseline), re-ran the full 12-item and scanner-privacy
test suites fresh, and confirmed the new `probe-scanner-bind` retry logic
and `emitProbeStage` gate cannot be used to bypass the guarded sequence. Two
Minor, non-blocking operability notes recorded (`AbandonScannerPreparation`
is implemented and tested but not yet wired into any production recovery
path, and `PrepareScannerLifecycle` does not self-heal a stale `.pending`
file left by a crash between create and rename — both fail closed rather
than open, so neither is a security bypass).

Status: both independent reviews returned zero Critical/Important findings
against commit `1eea363e5a6c9acdf672a2f54e6cf6d1f14cdc05`. Task 3R may
proceed. Live Phase 0 work (Task 4) remains separately gated on the Task 3R
commit landing and the worktree being clean.

## Post-Task-3R amendment: claudecli version-guard pin

Before Step 1 of Task 4, preflight discovered that no Claude Code `2.1.273`
build exists on this machine (only `2.1.270` via Homebrew and `2.1.233` via
`~/.local`), so the frozen `internal/claudecli` version guard was correctly
refusing to launch a live child (fail-closed, exactly as designed). Per the
"any code or command amendment requires... a fresh zero-finding review before
the live probe" rule, this was fixed and independently re-reviewed before
Task 4 proceeded.

- `fed055c` "fix: pin claudecli version guard to the installed 2.1.270 build"
  — repins the exact installed-version byte comparison from `2.1.273` to
  `2.1.270`. The frozen `--help` fixture's content is unchanged (confirmed
  byte-for-byte identical via SHA-256 between the two versions); only the
  version string changed. The fixture keeps its original filename
  (`testdata/help-2.1.273.txt`) to stay within the exact Task 3 staging
  allowlist rather than requiring a new preflight ruling for a rename.

**Independent read-only reviewer — zero Critical/Important findings.**
Confirmed the diff touches only the three files it claims (the version
string, its test expectations, and one test fixture's printed version) with
no encroachment on the approved Task 3 surface; confirmed the fail-closed
byte-equality comparison is unchanged in kind (still rejects any drift,
including whitespace-only variants); independently re-derived both the exact
installed version string and the `--help` SHA-256 match rather than trusting
the commit message; confirmed nothing in the repository string-matches the
fixture's filename to derive a version (so the stale filename cannot cause a
false accept/reject); and reran the affected tests fresh, both green. One
Minor, non-blocking, out-of-scope note recorded: `README.md` and
`docs/OPERATIONS.md` still describe an earlier, already-consumed live
acceptance run as validated against `2.1.273`, a version that no longer
exists on any install path on this machine — unrelated to this commit's
Phase-0 guard, left alone correctly.

Status: this amendment returned zero Critical/Important findings against
commit `fed055c`. Task 4 may proceed.

## Second post-Task-3R amendment: claudecli version re-pin (2.1.270 -> 2.1.282)

Between the previous amendment and the first live Task 4 attempt, the
locally installed Claude Code self-updated again (2.1.270 -> 2.1.282), and
this time the `--help` output text itself also changed (not just the
version string). The guard's `bytes.Equal` fixture check correctly refused
to launch a live child against the mismatch, exactly as designed.

- `1eda35d` "fix: pin claudecli version guard to the installed 2.1.282
  build" — updates both the pinned version string and the embedded fixture
  content (captured directly from `/opt/homebrew/bin/claude`, not the
  PATH-resolved `cmux-cli-shims` wrapper) to match. The fixture keeps its
  original filename to stay within the exact Task 3 staging allowlist.

**Independent read-only reviewer — zero Critical/Important/Minor findings.**
Independently re-derived both the exact installed version string (hex-dumped:
single trailing `\n`, no `\r`) and the `--help` SHA-256 match
(`06f5c4560d04939252e707e0bdee9c047e50aeb81ad8926a7ba74ec27f2432cd` on both
sides) against the real binary rather than trusting the commit message;
confirmed the diff touches only the four files it claims with no
encroachment on the approved Task 3 surface; confirmed the fail-closed
byte-equality comparison is unchanged in kind; confirmed no code in the
repository derives meaning from the fixture's filename (only its content);
and reran both directly affected tests fresh, both green.

Status: this amendment returned zero Critical/Important/Minor findings
against commit `1eda35d`. Task 4 may proceed.

## Live-readiness finding: workspace trust dialog on first Task 4 attempt

The first real Task 4 live-capture attempts (both via the owner's own
terminal and via an owner-approved automated real-terminal mechanism) failed
fast, before any credential access, classified as `phase0_probe_rejected`.
Diagnosis (temporary, fully-reverted stderr instrumentation added to a
worktree copy of `internal/phase0/probe_process.go` and
`internal/phase0/scenario_pty_unix.go`, never committed; `git status`
confirmed clean before and after) traced the failure to
`scenario_driver.go`'s `waitProbeOutput`, which correctly fails closed the
instant it observes a `"trust this folder"` prompt on the PTY. Claude Code's
workspace-trust state is tracked per-path in the owner's `~/.claude.json`
(`projects[<path>].hasTrustDialogAccepted`), and the probe's
`internal/phase0/probe_process.go` `childDir` is always a freshly created,
random-suffixed directory under `/private/tmp` that has never been seen
before, so the dialog fires on every run regardless of environment.

This is not a code defect: `--dangerously-skip-permissions` and non-TTY
`-p` mode (the two ways Claude Code's own `--help` documents for skipping
the trust dialog) are both already correctly excluded from the guarded
launch by design (R8). No source change was made or is needed. The owner
independently verified (via a disposable test directory the owner trusted
by hand, and a faithful standalone PTY-launch reproduction using the real
`claude` binary) that trust cascades from a trusted ancestor directory to
any subdirectory beneath it, including ones created after trust was
granted -- then trusted `/private/tmp` itself by hand, once, through Claude
Code's own normal trust dialog. This durably covers every future
randomly-suffixed probe run with no code change and no further owner action
required.

## Third post-Task-3R amendment: gateway hello-preflight carve-out

With workspace trust and the version pin both resolved, live Task 4 attempts
still failed with `phase0_probe_rejected` and zero PTY bytes. Temporary
stderr/file instrumentation, fully reverted with `git status` clean before
the fix, showed the exact sequence. Claude Code 2.1.282's first request is an
unauthenticated `HEAD /anthropic/api/hello` connectivity preflight, sent
before the item-1 `GET /anthropic/v1/models` discovery call. `probeGateway.ServeHTTP`
routed it into the missing-proxy-key branch: 401 plus `failArm()`. That call
failed every slot, and the driver's first `phase.wait()` woke about 150 ms
later with `slot_failed=true`. The Task 3 code already had this gap; the
newer client behavior is what exposed it.

- `b4e0c4b` "fix: let the phase zero gateway pass Claude Code's hello
  preflight" answers HEAD or GET on exactly `/anthropic/api/hello` with a
  static 200 before any key or arm logic. The carve-out mirrors the existing
  `/health` one, and the owner chose repeat-tolerant handling at any point in
  the session. POST and all path variants still fail closed.

**Independent read-only reviewer: zero Critical/Important findings.**
The reviewer confirmed the scope is limited to `probe_gateway.go` and its
test. They also confirmed the branch is stateless: no key lookup, observe
call, arm/slot mutation, forwarding or credential access, and no startup-ID
leak. They walked the path variants (`//`, trailing slash, `/./`, query
string, `%2F`) against the bare `http.Server` (no ServeMux) and found each
one either fails closed or reaches only the static 200. They ran the
`TestProbeGateway*` suite (pass) and an overlay run against the pre-fix
gateway, which fails with the live symptom (401), proving the test is a real
regression guard. Two Minor, non-blocking notes: the test's negative set
could add trailing-slash, double-slash and query variants; and hello
preflights are intentionally not recorded as observed exchanges.

Status: this amendment returned zero Critical/Important findings against
commit `b4e0c4b`. Task 4 may proceed.

## Fourth post-Task-3R amendment: Claude Code 2.1.282 compatibility (R26-R43)

The hello fix let the capture get further, but it still failed. The harness
was built and reviewed against fake Claude children, and the first real client
it met (2.1.282) differed from them in many places. Each difference was
diagnosed with an offline rehearsal: the real `claude`, the real wrapper and
gateway, and a scripted local upstream injected through a dev-only
`go build -overlay`. The overlay was never committed, sent no provider
traffic, used synthetic Pro credentials, and refused stage publication. The
final rehearsal completed both phases with all twelve items true.

Owner rulings for this amendment: step 1 becomes gateway-issued; the startup
quota probe is forwarded upstream unscored; the operator's global Claude
setup is accepted, and the probe then isolates itself from it with launch
flags.

- R26: `?beta=true` counts as an empty query when matching `/v1/messages*`
  steps, and is still relayed upstream.
- R27, R43: the driver clears the line with ^U, types the text, and submits
  `\r` as a separate write. Otherwise a long line reads as a paste and the
  interrupted item-8 prompt is restored into the input.
- R28: the probe launches `claude --setting-sources project,local
  --strict-mcp-config --permission-mode manual` with
  `CLAUDE_CODE_DISABLE_BACKGROUND_TASKS=1`. No settings file is written.
  Manual mode keeps permission prompts as fail-closed output and avoids the
  auto-mode security-monitor calls.
- R29: background calls are recognised only by exact shape and never touch
  step state. Quota probes and the /model "Hi" check are forwarded unscored,
  at most once per class per phase and never after a failure (93ab623).
  Session-title and next-prompt-suggestion calls get a minimal local stream.
  Anything else still fails closed.
- R30: the first quota probe triggers step 1 as a gateway_probe
  `GET /v1/models`, reusing that in-flight request's headers without keeping
  them. **Client-driven gateway discovery is not verified on 2.1.282**: with
  a subscription login the client logs
  `[gatewayDiscovery] skipped: no credential`. That is a product finding for
  `/model` in v1, not just a harness issue.
- R31, R32: the idle prompt is U+276F plus a no-break space, or the legacy
  `"> "`, followed by one second of terminal quiet. The prompt is drawn while
  a turn is still running, and input typed then is queued.
- R33-R37: conversation identity is the session, or the session/agent pair
  when `X-Claude-Code-Agent-Id` is present, because subagents now share the
  parent session. The last-user helpers skip trailing client `role:"system"`
  messages. A prompt may be preceded by `<system-reminder>` blocks. The
  expected tool result must appear exactly once among merged-history text and
  other-id results. `cache_control` may carry `ttl` "5m" or "1h".
- R39, R40: Pro discovery accepts `pro:*` and the generated
  `gpt-claude-pro-*` IDs, and never selects an `[1m]` ID. Enterprise
  `gpt-claude-ent-*` IDs stay unselectable. This gap predates 2.1.282: the
  Task 3 test stubbed the Pro handler with `pro:gpt-fixture`.
- R41, R42: item 3 holds the pre-compaction retry to the sentinel. The
  gateway already enforces its byte identity, and compaction rewrites the
  first user turn. Item 10 requires the initial thinking blocks to survive as
  an unchanged prefix, since 2.1.282 keeps all earlier thinking.

Commits: `7081881` "fix: make the phase zero harness drive Claude Code
2.1.282" and `93ab623` "fix: bound unscored phase zero background
forwarding".

**Independent read-only reviewer: zero Critical/Important findings on both.**
For 7081881 the reviewer confirmed:
- Fail-closed handling holds. A misclassified scripted request can only time
  out; it can never satisfy a step.
- A client cannot claim the gateway_probe source.
- Discovery runs at most once per phase.
- Pro/Enterprise isolation holds.
- The launch environment is still an allowlist. The flags write no settings
  file.
- Using overlays, both relaxed proof items can still be falsified.

Three Minor notes: M1 (flip tests missing), M2 (unbounded unscored
forwarding) and M3 (the proof does not record that discovery was
gateway-issued). M1 and M2 were fixed in 93ab623, and the re-review of that
commit found zero Critical/Important issues. It also noted that the new 503
on a repeated background call is a liveness-only risk; the post-fix
rehearsal covered it, with one quota and one "Hi" per phase. M3 stays as a
known limitation, because recording the source would change the published
stage schema.

Status: zero Critical/Important findings against commit `93ab623`. Live
capture is still blocked on the owner's side. `/Users/priyesh/.codex/auth.json`
currently holds a **free**-plan ChatGPT login: both its access and ID tokens
carry `chatgpt_plan_type: free`, issued 2026-09-19. The Pro-only import guard
correctly refuses it.

## Fifth post-Task-3R amendment: live native validation (R44-R50)

The offline rehearsal cannot show how the real model or the real API behave.
So the committed harness was run live with a logging-only overlay: real
Claude Code 2.1.282, real Opus, real `api.anthropic.com`, stage publication
suppressed. The Pro phase always stopped at `importPro`, because
`~/.codex/auth.json` is a free-plan login, so no Pro or Enterprise traffic
occurred. Each gap was fixed and re-run:

- R44: upstream requests drop `Accept-Encoding`. The relayed client offer
  had produced a brotli `/v1/models` body the gateway could not parse. This
  gap predates 2.1.282.
- R45/R50: the Agent description is a model-chosen label. It is held to the
  `Phase0 fixture A|B` prefix plus a printable-ASCII suffix of at most 64
  bytes. `subagent_type` may be absent (the tool's general-purpose default)
  or exactly `general-purpose`. The prompt still has to match exactly.
- R46: the synthetic marker seed emits text and tool input as deltas.
  2.1.282 reported "file_path ... provided as unknown" for input embedded
  in `content_block_start`.
- R47: marker-return is closed locally. Relaying the fixture-signed
  thinking got 400 from the real API, and the client's retry was
  unscriptable. Item 11's evidence is the client's round-trip request.
- R48: after seeding, every native forward drops the fixture-signed block.
  It stays in client history, and every request carrying it drew 400.
  Item 10 judges unchanged thinking over the client's own blocks.
- R49: native-only `CLAUDE_CODE_EFFORT_LEVEL=max`, plus "ultrathink" in the
  item-9 prompt. Adaptive thinking had skipped the item-9 turns. The Pro
  surface rejects effort `max`, which the rehearsal caught, so Pro keeps its
  default.

Live result (`ffb5361`): the native phase completed all 22 actions. The
partial proof held items 1-8 and 10-12 plus `NativeSigned`. The offline
rehearsal of the same tree completed 12/12, including `ProSigned`.

**Independent read-only reviewer: zero Critical/Important findings against
`ffb5361` and `e2e228f`.** The reviewer verified that:
- the local marker-return path runs only for the armed, validated
  marker-return step;
- the cleaner can remove only fixture-signed blocks;
- the Agent policy has no bypass;
- dropping `Accept-Encoding` leaves item-5 evidence unchanged;
- effort `max` is native-only and cannot be overridden by the operator.

Using overlays, item 10 remains falsifiable with the fixture block in
history. That test was committed as `e2e228f`, closing M1. Known limitation
(M2): after seeding, native forwards that carry the fixture block are
re-marshalled. The JSON means the same thing, but keys are sorted and
`<`, `>`, `&` are escaped. They are no longer byte-for-byte relays and
prompt-cache prefix bytes change. The existing after-restart forward already
did this, and the proof is unaffected.

Status: zero Critical/Important findings against `e2e228f`. The live Task 4
capture is still blocked on owner action only. Codex must be signed in to the
**Pro** account so that `~/.codex/auth.json` carries
`chatgpt_plan_type: pro`.

## Sixth post-Task-3R amendment: Pro phase against real Codex (R51-R53)

In session, the owner explicitly authorised using their business-plan
(Enterprise) login as a stand-in for Pro, for validation only. The run used
an uncommitted overlay that let the plan checks also accept `business`, and
stage publication was suppressed. The committed plan guard is still Pro-only.

- R52: the Codex client uses `probeCodexClient`, which negotiates HTTP/2.
  chatgpt.com answers with HTTP/2 frames, so the HTTP/1.1-only native probe
  client made every catalog refresh fail as "provider transport error".
  This gap predates 2.1.282, and the recorded P0.1 contract already says
  HTTP/2.
- R53: the Pro prompt now tells the model to reason briefly, reply DONE and
  not use tools. With only the bare marker, the Codex model had tried
  `Bash`, which the gate correctly rejected.
- R51: `DISABLE_AUTOUPDATER=1` in both phases. Claude Code 2.1.283 shipped
  mid-work, and the "Update available" notice is fail-closed output.

**Live result: one capture completed the full proof.** Native ran on real
Opus 5.5 and the Pro phase on real Codex. Items 1-12, `NativeSigned` and
`ProSigned` were all true, and the source auth file was byte-identical
afterwards.

**Independent read-only reviewer: zero Critical/Important findings against
`8138ac7`.** Confirmed:
- no plan or subscription guard was relaxed; the overlay is not in the tree;
- the Codex transport stays bounded, proxy-less and identity-encoded, and
  shares nothing with native;
- the Pro prompt change leaves the evidence and the tool gate intact;
- the updater switch only turns behaviour off.

Known limitation (Minor, pre-existing): a Pro turn that streams for more
than the probe client's 2-minute total timeout would fail closed. The
scripted Pro turn is a single word.

Product finding: Claude Code 2.1.282 only runs gateway model discovery when
it holds an API credential (`ANTHROPIC_AUTH_TOKEN`, `apiKeyHelper` or an
API key). With a subscription login it does not run discovery, either at
startup or when the `/model` picker opens (the picker lists only built-in
models). The upstream changelog documents discovery with those credentials
(for example the fix in 2.1.275 for `apiKeyHelper`-only sessions) and
never with subscription OAuth.

Status: zero Critical/Important findings against `8138ac7`. The harness is
live-validated end to end. The real Task 4 capture still needs a
**Pro-plan** Codex login, which the owner has to provide.

## Seventh post-Task-3R amendment: business-plan stand-in for Pro (R54)

Owner ruling R54: with no Pro login available, the owner explicitly accepted
their business-plan (Enterprise) Codex login as the Task 4 Pro-phase
evidence. `d7ee3b1` routes the four Pro-phase plan checks through
`probeAcceptedPlan`, which accepts exactly `pro` or `business`. The login
still lands only in the probe's isolated, temporary Pro slot.

**Independent read-only reviewer: zero Critical/Important findings against
`d7ee3b1`.** The reviewer confirmed:
- exactly the four checks changed, with an exact case-sensitive
  `{pro, business}` match;
- the credential, router, codex and config packages, and the proxy's
  subscription isolation, are untouched;
- the source-auth identity, lifetime, no-refresh, generation and
  Enterprise-pending guards are unchanged.

Known limitation (Minor, provenance): the published proof and stage do not
record which plan was imported. A stage captured on the business login looks
the same as a Pro one. The Task 4 evidence below comes from the
**business-plan** login under R54. Together with M3 (discovery is
gateway-issued), this is recorded here because the stage schema does not
carry it.

## Eighth post-Task-3R amendment: controller-removed phase directories on macOS (R55)

The first real Task 4 capture completed both phases, then the wrapper threw
the result away. After the controller erases its phase directories, the
wrapper required `st_nlink == 0` on its held descriptor, but APFS reports 2
for an open, removed directory. So every successful capture on macOS ended
as `phase0_probe_rejected`. This gap predates the 2.1.282 work.

`8dd88ab` now proves the removal portably. `st_nlink == 0` is still
accepted. Otherwise a probe `mkdir` through the held descriptor must fail
with `ENOENT`. A directory that was only renamed away accepts the probe, and
the wrapper then fails closed. The same commit raises a test-only re-exec
budget from 1s to 5s; that test flaked 1 run in 20 under load at the
reviewed HEAD. The offline success path now completes: scan clean, verify
passes, stage published. That fake-data stage was discarded.

**Independent read-only reviewer: zero Critical/Important findings against
`8dd88ab`.** Confirmed:
- `ENOENT` from `mkdirat` is sound proof of unlinking on Linux and macOS;
  every other error, and any path substitution, fails closed;
- the published stage is never passed to `remove()` on success;
- nothing else relies on a removed directory reporting `st_nlink == 0`.

Known limitations, both Minor:
- M1: a hostile process running as the same user can race to leave the
  probe behind in a renamed-away directory. That path still fails closed.
- M2: the pre-existing Go check `st.Nlink < 2` at `legacy_compat.go:245`
  can never fire on APFS. It is harmless, because the stage is opened by
  path.

## Task 4 Step 2: independent review of the live compatibility stage

The stage `a2935b1948d3bab5573ef1d0de5b72b0` was produced by the committed
`scripts/run-phase0.sh capture` at `bd73d7e`, with no overlay. Native ran
against real Claude Code 2.1.282 and the Anthropic API. The Pro phase ran
against real Codex using the owner's business-plan login under R54. The
capture exited 0, the stage verifier passed, the stage secret scan was
`clean`, and the source auth file was byte-identical afterwards.

**Independent read-only stage reviewer: APPROVED, with zero
Blocker/Major/actionable-Minor findings** against Task-3 commit
`8dd88ab712c6fd52573cba607417084649870a98`. Rubric
`14bda7a1c1f8d1dd1e1aba037012519cda1190c43375b629bcb422551d4c9121`.

The reviewer re-derived these digests:
- `stage.json`: `238e0bf4ffb3d8ccc41143e42c29a114305ff98aee0db9499d7677fe75943fb9`
- fixture: `73e8149e54476e38f0e70453f5ed709085e31547b00baadadaf38d0b230b9b8e`
- record: `f9bb0122cfa8dc2b998e0082de2040554136e886f427202b543b2bb19917e0a2`
- state: `4a05feb4bf8ac7230a946d03bca56fb6da8bdff837c2d85d74f60dd85d15e471`
- prior inventory: `2f23bec59e900309188067fd7e92a70a7dd988b125b4ab4f8f8de27f3933fce4`
- evidence prefix: 7120 bytes, `1915b205b3adcff4cc7875d50514707325f8607eb370d6e072cafde3c7695a78`

The reviewer also confirmed:
- the fixture reports native thinking all signed, with no legacy, unsigned
  or redacted thinking, and Pro Codex thinking signed;
- the build is `claude-cli/2.1.282` and the native model is
  `claude-opus-5-5`;
- the record is epoch 1, not after 2026-10-31T23:59:59Z;
- every file is canonical, and the stage holds no sensitive content.

Informational only: the plan used (R54) is not recorded in the stage, as
already noted above. The epoch-1 policy covers only the observed native
model, and any other model fails closed.

## Task 4 Steps 3-4: installation, evidence commit, finalization

- Step 3 (approval commit `7628013`): install verified, the installed target
  verified, closed evidence appended to `docs/PHASE0-GO-NO-GO.md`, and the
  post-append scan of repository, compatibility directory and retained stage
  was `clean`.
- Step 4 plan gap: `TestLegacyCompatibilityPendingCanonical` pinned the
  embedded policy to `pending`, which cannot hold after installation. Fixed
  in `c10c0fd`, which accepts pending or epoch1 and touches neither the
  compatibility directory nor the evidence file, so finalize's parent checks
  still hold. The independent reviewer found zero Critical/Important. Its
  Minor note was to pin epoch1 once the evidence was committed; that was
  done in `83cb3ff`, reviewed with zero findings.
- Step 4 ordering: two `phase0` wrapper tests run the real capture wrapper,
  which refuses a dirty compatibility directory. They can pass only after
  the evidence commit. A scratch clone with the evidence committed passed
  the whole package. The pre-commit run also hit the 10-minute test timeout
  while the host was in maintenance sleep.
- Evidence commit `a9d5853` ("test: freeze multi-provider compatibility
  evidence") was made through the exact `--task 4` map. After the commit,
  `go test ./internal/transition ./internal/phase0 -count=1 -timeout 60m`
  passed and `git diff --check` was clean. No child process remained, and
  the source auth file was byte-identical.
- Finalization: `legacy-compat-stage-finalize` verified installed state
  `4a05feb4bf8ac7230a946d03bca56fb6da8bdff837c2d85d74f60dd85d15e471`,
  approval `7628013` and evidence `a9d5853`, then removed the stage.

Status: Task 4 is complete. The embedded compatibility policy is epoch1 for
`claude-cli/2.1.282` and `claude-opus-5-5`, valid until
2026-10-31T23:59:59Z.

## Owner-decision amendment A1: Codex model selection on Claude Code 2.1.282

**Trigger.** Spec §8 requires Phase 0 to prove that the installed Claude Code
runs gateway discovery with saved subscription OAuth plus
`ANTHROPIC_CUSTOM_HEADERS`. If it never does, "implementation pauses for a
revised client-side compatibility design rather than weakening
authentication". Claude Code 2.1.282 never does.

**Evidence.**
- Setup: `CLAUDE_CODE_ENABLE_GATEWAY_MODEL_DISCOVERY=1`, gateway base URL, the
  proxy key header, and no API key or auth token.
- Claude Code's own debug log says `[gatewayDiscovery] skipped: no credential
  (ANTHROPIC_AUTH_TOKEN, apiKeyHelper, or API key)`.
- No `GET /v1/models` reaches the gateway, either at startup or when `/model`
  is opened, and the picker shows only Anthropic's models.
- `CLAUDE_CODE_MODEL_CATALOG_URL` is never fetched either.
- With the v1 README setup (`ANTHROPIC_API_KEY=<cdx key>`), the picker lists
  all 31 gateway models. Claude Code then warns that "ANTHROPIC_API_KEY or
  another auth source is set and takes precedence" over the claude.ai login.
  In that mode a native Claude model would reach the gateway without the
  subscription OAuth token, which §6.1 forbids.
- The upstream changelog describes discovery only for API-credential sessions
  (2.1.275: discovery "never running when `apiKeyHelper` is the only
  credential").
- Typing `/model gpt-claude-pro-5-5-fast` does switch models. The live Phase 0
  Pro phase did exactly this, and the gateway routed every Pro request.

**Owner decision (2026-09-27): keep the subscription-login security model and
select Codex models by exact alias.** Authentication is not weakened.
`ANTHROPIC_API_KEY` and `ANTHROPIC_AUTH_TOKEN` stay unset (§6.1 unchanged).

**Amended normative text.** The frozen spec and plan stay byte-identical; this
record governs where they conflict.
- §8: the unpinned `GET /v1/models` merged-discovery endpoint is still
  implemented and tested exactly as specified. It serves clients that call it,
  such as API-credential sessions and future Claude Code versions. On 2.1.282
  subscription-login sessions the client does not call it. Codex models are
  selected by exact alias with `/model <alias>` or `--model <alias>`. The
  Phase 0 item-1 evidence is gateway-issued (R30); client-driven discovery is
  recorded as unverified on 2.1.282.
- §18 first criterion, replaced: "`/model` lists the native Claude models the
  client shows for the active login. Every advertised Codex variant is
  selectable and switchable by exact alias (`/model <alias>` or
  `--model <alias>`) without restarting Claude Code or editing settings. The
  unpinned discovery endpoint returns the merged catalogue to any client that
  requests it."
- Task 17 operator documentation: document exact-alias selection and the
  alias grammar, list the current aliases, and explain why the picker does not
  list them on subscription login. `ANTHROPIC_CUSTOM_MODEL_OPTION` may
  optionally pin one default Codex alias into the picker. Never recommend
  `ANTHROPIC_API_KEY` or `ANTHROPIC_AUTH_TOKEN` for the multi-provider route.
- Task 18/19 acceptance: prove native-to-Codex and Codex-to-native switching
  by typed exact alias in one running Claude Code session. Prove the merged
  discovery endpoint by a direct authenticated HTTP call, not by the client
  picker.

**Re-evaluation trigger.** If a later pinned Claude Code build runs gateway
discovery with subscription OAuth, the original §8/§18 picker criterion is
restored, which needs a new Phase 0 capture for that build.

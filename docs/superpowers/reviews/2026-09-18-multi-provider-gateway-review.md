# Multi-Provider Gateway Spec and Plan Review

**Date:** 2026-09-18
**Spec:** `docs/superpowers/specs/2026-09-18-multi-provider-claude-codex-gateway-design.md`

## Review contract

This rubric was frozen before the adversarial review began. A review iteration
passes only when every criterion has concrete evidence and there are no
unresolved actionable findings. An external uncertainty is acceptable only when
the spec converts it into a precise Phase 0 gate with an observable outcome, a
safe failure state, and a stop condition.

Findings are classified as:

- **Blocker:** can violate authorization, expose credentials, corrupt durable
  state, or make the central workflow impossible.
- **Major:** can cause incompatible behavior, incorrect continuity, unreliable
  operation, or an untestable implementation.
- **Minor:** creates avoidable ambiguity, maintenance cost, or incomplete
  evidence without invalidating the architecture.

Each finding must identify the violated criterion, evidence, downstream impact,
and an exact disposition: spec change, plan change, explicit deferral, or
evidence-backed rejection.

## Frozen review criteria

### R1. Requirement and precedence fidelity

- Preserve conversation-approved decisions over older source documents.
- Maintain seamless `/model` switching without restarts or repeated settings
  edits.
- Keep Claude account selection in Claude Code and Codex account routing in the
  proxy.
- Preserve all previously approved Codex Enterprise-use limits and source-auth
  immutability.
- Detect requirements that are stated but have no acceptance evidence.

### R2. Endpoint and wire-protocol compatibility

- Cover Messages, streaming Messages, token counting, model listing, model
  detail, health, and readiness.
- Preserve required Anthropic request headers, unknown future capability
  headers, response headers, statuses, error bodies, SSE framing, pings, and
  ordering.
- Avoid request reconstruction on the transparent path except for the approved
  active-handoff exception.
- Define pagination, redirects, compression, trailers, HTTP versions, content
  types, and unsupported methods sufficiently for implementation and tests.

### R3. Authentication, credential isolation, and privacy

- Make local proxy authentication unambiguous on every route.
- Prove Claude OAuth can reach only the fixed Anthropic origin.
- Prove Codex credentials and account headers cannot cross subscriptions or
  providers.
- Ensure no credential, token-derived identity, account ID, prompt, tool data,
  thinking signature, encrypted reasoning, or handoff text is persisted or
  emitted unintentionally.
- Cover redirects, proxies, environment variables, logs, panics, dumps,
  fixtures, SQLite, Sentry, and error reflection.

### R4. Model identity, discovery, context, and effort

- Use one authoritative Codex registry for discovery and dispatch.
- Preserve advertised aliases and callable compatibility aliases.
- Define collision, ordering, detail lookup, pagination, degraded discovery,
  cache behavior, and future native Claude model handling.
- Preserve `[1m]`, extended-context, speed/service-tier, and reasoning-effort
  semantics without claiming unsupported capability.
- Ensure dispatch cannot silently choose the wrong provider.

### R5. Session identity and handoff state machine

- Define session keys, missing-session behavior, provider/model identity,
  current/pending/committed states, retry reuse, response commencement, and
  eviction.
- Cover repeated switches, rapid concurrent turns, concurrent subagents,
  retries, server restart, login switch, compaction, and anchor mismatch.
- State synchronization and ownership must be race-safe and bounded.
- No state transition may reuse OpenAI encrypted continuity across
  subscriptions.

### R6. Conversation, tool, and thinking continuity

- Strip only provider-incompatible thinking/signature content at a boundary.
- Preserve visible text, images, tool use, tool results, identifiers, ordering,
  and retired-tool history needed for compaction.
- Define summary schema, validation, prompt-injection treatment, injection
  location, deterministic reapplication, and retirement.
- Verify Claude-to-Codex, Codex-to-Claude, and repeated round trips, including
  switches while a tool call is outstanding.

### R7. Streaming, cancellation, retry, and partial responses

- Separate upstream transport failures from best-effort observer failures.
- Define pre-header, post-header, mid-stream, terminal-frame, idle-timeout,
  malformed-event, and client-cancellation behavior.
- Prevent automatic duplicate inference and preserve Claude Code recovery
  signals.
- Ensure response commitment and transition commitment cannot diverge.

### R8. Resource and concurrency bounds

- Bound request bodies, response observation, SSE lines/events, handoff output,
  in-memory state, catalogue work, goroutines, connections, idle streams, and
  concurrent native requests.
- Analyze worst-case memory as request size times concurrency plus handoff and
  stream buffers.
- Define overflow behavior without converting optional metering into backpressure.
- Include race, leak, cancellation, and repeated-concurrency evidence.

### R9. Persistence, migration, retention, and rollback

- Preserve every existing SQLite row and constraint through migration.
- Keep Codex-only enums separate from provider-aware metering types.
- Recreate indexes, foreign/uniqueness/check constraints, pruning behavior, and
  CLI queries after table rebuilds.
- Define migration failure atomicity, downgrade/rollback expectations, backup
  guidance, and compatibility with existing data directories.

### R10. Metering, diagnostics, and Sentry

- Define provider/account/request-kind attribution and handoff correlation.
- Make accounting best-effort and non-interfering with response delivery.
- Ensure diagnostic fields traverse every layer and closed allowlist.
- Preserve local rotation/retention and sanitized Sentry behavior.
- Do not claim Claude plan identity, remaining quota, or monetary cost.

### R11. Configuration, readiness, and operator workflow

- Keep production Anthropic origin fixed and test origins dependency-injected.
- Strictly validate every new field and define zero-value behavior.
- Do not claim per-request OAuth health at startup/readiness.
- Specify the one-time Claude configuration migration, normal startup, model
  switching, account switching, diagnostics, backup, and rollback.
- Run development/live validation on an isolated port without stopping the
  user's normal server or mutating global settings.

### R12. Codebase fit and interface feasibility

- Map every new responsibility to a focused package/file and exact interface.
- Identify required refactors of current private model selection, body
  ownership, runtime construction, audit completion, and meter schema.
- Avoid circular dependencies and avoid broad unrelated refactors.
- Define interfaces needed by parallel tasks before those tasks begin.

### R13. Test and acceptance completeness

- Give each normative requirement a deterministic unit/contract/integration
  test or explicit live evidence.
- Freeze sanitized fixtures for external behavior.
- Cover failure paths without unnecessary paid inference.
- Preserve Enterprise inference limits and maximize Pro/fixture testing.
- Require formatting, static analysis, unit/integration tests, race detection,
  concurrency repetition, leak checks, secret scans, and a real Claude Code
  tool loop.

### R14. Ambiguity, scope, and future-stage traps

- Remove placeholders, contradictory terms, undefined types, and discretionary
  behavior that would force implementers to invent policy.
- Separate required v1 behavior from explicit deferrals.
- Check YAGNI and reject architecture that is not needed for seamless switching.
- Identify assumptions that become expensive or irreversible later.
- Ensure completion and stop conditions are objective.

## Review method

1. Run independent security/protocol, continuity/state, and
   implementation/operations reviews against R1-R14.
2. Reconcile duplicate or conflicting findings using repository evidence and
   authoritative current documentation.
3. Amend the spec and record every disposition.
4. Run a fresh-eyes second review against the amended spec.
5. Repeat until all R1-R14 criteria pass with no unresolved actionable finding.
6. Produce the implementation plan from the passing spec.
7. Review the plan against the same rubric plus task ordering, interface/type
   consistency, TDD granularity, exact commands, commit boundaries, and complete
   spec traceability.
8. Repeat plan review and amendment until no actionable finding remains.

## Spec review iteration 1

Three independent reviews covered protocol/security, transition/state, and
storage/delivery while the primary reviewer ran R1-R14 across the whole spec.
Their findings were consolidated as follows:

| ID | Severity | Finding | Disposition |
|---|---|---|---|
| S1 | Blocker | Enterprise inference authorization referenced exhausted ledgers ambiguously | Spec now authorizes zero Enterprise inference, forbids live overflow/Enterprise aliases, and prohibits ledger reset/reuse |
| S2 | Major | Discovery collision policy disagreed with dispatch/detail | Exact Codex aliases now win list/detail/count/inference; native collision is suppressed and diagnosed |
| S3 | Major | Discovery deadline and pagination were undefined | Added two-second deadline, local fallback, v1 `limit=1000` contract, cursor rejection, and `has_more` stop gate |
| S4 | Blocker | Credential/header isolation and fixed-origin transport were incomplete | Added per-provider header matrix, duplicate rejection, credential stripping, fixed origin, `Proxy:nil`, no cookies, disabled automatic compression, and no redirects |
| S5 | Major | Model extraction allowed parser differentials | Added strict single-root scanner, exact nonblank model requirement, duplicate/trailing rejection, and fixtures |
| S6 | Blocker | Session ID and compaction assumptions were ungated | Added Phase 0 stability/subagent and compaction-sentinel stop gates |
| S7 | Major | Concurrent transitions, same-provider updates, retry identity, and stale callbacks lacked linearization | Added committed binding, per-session serialization, generation/transition CAS, exact HMAC retry identity, waiter bounds, and acceptance rules |
| S8 | Major | Summary schema, injection trust, anchor canonicalization, retirement, and restart recovery were underspecified | Added closed JSON schema/bounds, untrusted-data wrapper, canonical HMAC anchor, RawMessage preservation, retirement thinking strip, and foreign-signature recovery |
| S9 | Major | Wire behavior omitted queries, content encoding, trailers, methods, and pre-header errors | Added raw-query, 415/405, trailer, compression/entity-byte, and 502/504 contracts |
| S10 | Major | Resource limits were asserted after allocation and observer bounds could affect delivery | Added pre-body slots, fixed acquisition order, numeric limits, fail-open observer behavior, overload responses, and a 212 MiB default buffer formula |
| S11 | Major | Migration and metering required implementer policy | Froze migration-12 schema matrices, preflight, indexes, atomic verification, types, row rules, CLI columns/order/ratios, and retention behavior |
| S12 | Major | Diagnostic fields could disappear and existing body hashes/tool names violated the privacy statement | Froze the end-to-end diagnostic path/enums and required removal of persisted body hashes, tool names, provider messages, plus stream wiring repair |
| S13 | Major | Configuration/readiness behavior was discretionary | Added defaults/ranges/cross-checks, degraded handoff mode, and exact provider-independent readiness semantics |
| S14 | Major | Conceptual packages and callback prose were unsafe for parallel execution | Added exact package ownership, dependency boundaries, BodyView/registry/adapter/observer contracts, and primary-owned composition |
| S15 | Major | Isolated-port testing could mutate or refresh live state | Added fresh temp directories, Pro-only no-refresh acceptance mode, token-expiry/port/startup-ID preflights, and normal-data exclusion |
| S16 | Major | Test completion and rollback were not reproducible | Added non-live Make targets, repeat counts, traceability requirement, forward-only backup/restore, and exact Claude-setting restoration |

One reviewer recommended committing a provider transition for any received
upstream status, including 4xx/5xx. This was rejected: an error response does
not add an assistant turn to the conversation and must leave the previously
accepted binding authoritative. The amended contract instead synchronizes
transition acceptance with the first successful 2xx downstream commitment;
non-2xx is an exactly-once rejection, while post-2xx failure retains the target.

## Spec review iteration 2

Fresh protocol, transition-state, and storage/operations reviewers re-ran the
entire amended specification against R1-R14. All findings were accepted and
resolved:

| ID | Severity | Finding | Disposition |
|---|---|---|---|
| S17 | Major | Response acceptance could commit downstream while a stale/evicted CAS silently failed | Session entries are pinned through completion, `TryAccept` is synchronous and fallible before `WriteHeader`, capacity is rejected before dispatch, and defensive conflict returns precommit 503 without redispatch |
| S18 | Major | Anchor absence could not distinguish compaction from retry/truncation | Absence/mismatch now suspends rather than retires or relocates a bridge; exact-anchor reapplication, replacement, TTL, and LRU rules are frozen |
| S19 | Major | A failed-open second-leg switch could retain an obsolete bridge | Pending transitions carry `candidate|none`; accepted switches atomically replace or clear, while rejection retains the prior bridge |
| S20 | Major | Restart recovery guessed provenance from an unsafe signature shape | First inference per post-restart session now strips all historical thinking for either provider and initializes state only on acceptance |
| S21 | Major | Non-stream upstream bodies and blocked downstream writers had unbounded liveness | Added progress-based upstream-body and downstream-write deadlines with precise pre/post-commit behavior and leak tests |
| S22 | Major | Provider-controlled error type/code/parameter could reach JSONL or Sentry | Added byte bounds and strict ASCII/structural-path grammars; nonconforming fields are independently discarded |
| S23 | Major | Summary response was bounded only after parsing | Every status is read through `max_summary_bytes+1`, overflow cancels/zeroes/fails open, and provider token limits are not memory controls |
| S24 | Major | Merged discovery was unbounded on the local catalogue side | Added alias/local-byte/merged-byte ceilings, startup rejection, atomic-refresh behavior, and whole-upstream fallback rather than partial merge |
| S25 | Major | Peak-memory formula undercounted the non-stream observer | Defined a 4 MiB capped tee, discard-on-overflow behavior, and corrected the envelope from 212 MiB to 228 MiB |
| S26 | Major | Migration preflight covered only one of several stronger constraints | Preflight now projects every legacy row through every new/retained predicate and emits only constraint code plus failing count before any write |
| S27 | Major | Handoff metering attribution was ambiguous between source and target | All handoff dimensions come from the committed source binding; parent points to the target request and pre-usage failure writes no row |
| S28 | Major | Readiness example contradicted the retained providers contract and omitted 503 | Froze deterministic Pro/Enterprise entries plus exact 200/503 shapes and bounded local failure components |
| S29 | Major | No safe mechanism was defined for the Pro token-lifetime acceptance gate | Added local in-memory JWT `exp` parsing with no network, refresh, persistence, logging, or validity claim; malformed/short lifetime stops live work |
| S30 | Major | Schema 12 downgrade boundary began too late | Schema 12 is forward-only immediately when its transaction commits; old processes must be stopped and whole-directory restore precedes old binary startup |

The review also preserved the earlier decision that ordinary summary-generation
failure fails open, while an impossible coordinator acceptance conflict is a
state-safety failure and must stop before response commitment rather than allow
wire/state divergence.

## Spec review iteration 3

The third pass re-read the complete amended design rather than checking only
iteration-2 deltas. Protocol/security, state/continuity, storage/delivery, and
the primary cross-cutting review found these additional interactions:

| ID | Severity | Finding | Disposition |
|---|---|---|---|
| S31 | Major | Gate release, entry pins, sequential reuse, and cancellation-vs-acceptance contradicted one another | Separated ref-counted pins from a through-`Finished` session gate, removed same-session concurrent singleflight, and added an atomic request phase with both race orders |
| S32 | Major | Cold-start and suspended-anchor thinking stripping could break a native extended-thinking tool continuation and violated byte transparency | Suspension now leaves same-provider bytes untouched; restart uses verifiable proxy-origin markers and a gated one-time legacy rule instead of unconditional stripping |
| S33 | Major | Token counting lacked a non-mutating projection for unbound, suspended, or provider-change state | Added pure snapshot projection, exact marker/boundary sanitization, eligible-anchor-only injection, no state/LRU mutation, and a full provider/state matrix |
| S34 | Major | Mutable clones for ordinary reapplication/counting and discovery/catalogue buffers were omitted from memory accounting | Defined clone ownership for every protected slot and handoff, a symbolic formula, 352.625 MiB default, overflow-safe arithmetic, and a fixed 512 MiB configuration ceiling |
| S35 | Major | Transition and summary request growth from escaped bridges was unbounded | Added a checked 256 KiB default mutation-overhead budget, separate target/summary bounds, fail-open overflow behavior, and no partial mutation |
| S36 | Major | Configuration lacked per-field maxima and cross-field constraints | Added an exact maximum table, waiter/output/model ceilings, SSE ordering, catalogue-response, concurrency, and computed-memory validation |
| S37 | Major | Migration preflight and copy could observe different snapshots; digest framing was undefined | Added pre-any-pending-write diagnostics, locked `BEGIN IMMEDIATE` recheck, two-starter serialization, and a versioned storage-class/length-framed SHA-256 contract |
| S38 | Major | Shared interfaces were not compilation-complete and no provider-neutral summary abstraction existed | Defined all body/provider/registry/outcome/usage types, summary input/result/generator, coordinator preparation/count contracts, gateway adapter ownership, import DAG, and compile-only assertions |
| S39 | Major | Native response headers/trailers, content-type parameters, and detail queries were underspecified | Added closed response denylist, preservation for both stream modes, exact media parsing, and route-specific raw-query rules |
| S40 | Major | Panic/server-error paths could bypass privacy sinks | Added value-free top-level/goroutine recovery, sanitized bounded server logger, fixed diagnostic code, dump prohibitions, and marker-leak tests |
| S41 | Minor | Transport failures such as downstream stall had no schema field | Added closed transport and observer outcome enums to the end-to-end diagnostic contract |
| S42 | Minor | Discovery ordering had no comparator | Froze Codex-wins de-duplication followed by raw UTF-8 `id` ordering |
| S43 | Minor | Phase 0 still described anchor retirement after runtime changed to suspension | Phase 0 now proves compaction continuity only; absence never authorizes retirement |
| S44 | Major | Isolated startup-ID verification had no health wire field and readiness omitted optional existing plan metadata | Added a random non-secret 32-hex process ID to health and bounded optional plan handling in readiness |
| S45 | Major | Restart marker migration itself lacked a client-compatibility proof | Added exact HMAC marker format/key behavior and hard Phase 0 gates for native-shape noncollision, legacy Pro signing, marker round-trip, and native tool continuation |

No finding was deferred. The restart-marker rule intentionally replaces the
iteration-2 cold-strip decision: it satisfies the same cross-provider safety
goal without rewriting ordinary native history.

## Spec review iteration 4

Storage/delivery returned zero findings, while the state and protocol passes
found further migration/security edge cases. The primary pass also expanded
resource and anchor scrutiny:

| ID | Severity | Finding | Disposition |
|---|---|---|---|
| S46 | Major | Legacy degraded mode could have emitted unsigned Codex thinking | Compatibility proof now requires native thinking always signed; epoch-gated unbound migration strips legacy unsigned thinking or requires fresh conversation/review |
| S47 | Minor | Count projection interface implied holding a session pin through upstream despite prose saying otherwise | `ProjectForCount` now releases the entry after an independent clone; projection release owns only clone zeroing |
| S48 | Blocker | Forwarded `Location`/`Refresh`/`Alt-Svc` could make Claude follow away from the fixed proxy and resend credentials | All actionable redirect headers are denied; status/body remain, and an auto-follow client leak test is required |
| S49 | Major | Upstream `Trailer` declaration could disagree with filtered trailers | Upstream declaration is denied; only filtered names are predeclared and values copy after EOF for both HTTP versions |
| S50 | Major | Legacy shape heuristic was indefinite and unbound to the probed client/model set | Added exact build/model/fixture compatibility epoch, runtime matching, unknown-drift disablement, and 2026-10-31 sunset |
| S51 | Major | Persistent marker MAC framing/base64 rules were ambiguous | Froze exact byte input, route byte, raw nonce, unpadded canonical base64url, decoded lengths, re-encoding, constant-time compare, and golden vectors |
| S52 | Major | Phase 0 did not exercise marked-Codex restart into Anthropic cleanup | Added the combined fixture-only restart/boundary sequence with visible/tool preservation |
| S53 | Major | One 64 KiB limit incorrectly covered both provider response envelope and validated content | Split 256 KiB response and 64 KiB content defaults/maxima, added both to contracts/formula, and required exact-limit provider fixtures |
| S54 | Major | Panic recovery could not satisfy exactly-one observer termination | Added observer phase plus internal-panic pre/post enums and phase-aware terminal callback before release |
| S55 | Major | Go's default SIGQUIT could still dump sensitive goroutine stacks | Added pre-goroutine SIGQUIT interception, sanitized graceful shutdown, delayed signal restore, and a marker-bearing subprocess test |
| S56 | Major | Connection-pool bounds were implicit and outside the buffer formula | Froze active/idle/per-host/header/idle-timeout bounds, shutdown idle close, and HTTP/1.1/HTTP/2 FD convergence tests |
| S57 | Major | Shared subagent session IDs had no negative outcome | Shared IDs are now a design stop unless a separately observed discriminator is reviewed and added |
| S58 | Major | Health startup ID was learned and verified from the same untrusted endpoint | Acceptance now uses an `O_EXCL` 0600 ID file in the parent-owned 0700 directory after bind, then compares health before live traffic |
| S59 | Major | Model/config/header allocations had residual unbounded dimensions | Added 1 MiB header caps, 512-byte IDs, alias/target/denylist/config-size bounds, and atomic invalid-snapshot behavior |
| S60 | Major | Anchor identity could drift with cache markers and no-user injection was discretionary | Anchor projection excludes only content-block cache controls, Phase 0 covers reapplication, and exact string/array/no-user mutation rules are frozen |

The response-header blocker was resolved before any implementation planning.

## Spec review iteration 5

The fifth whole-spec pass found two shared state/API defects and five additional
protocol/resource gaps. The primary reviewer also tightened method and usage
semantics. Storage/delivery independently returned zero findings before these
amendments:

| ID | Severity | Finding | Disposition |
|---|---|---|---|
| S61 | Major | Boolean acceptance and phase-read-then-callback recovery could not distinguish cancellation/conflict or linearize panic with downstream commitment | Replaced both with a closed acceptance result, a tracked first-write commit operation that atomically installs state, deferred panic completion/rollback, and one atomic panic terminalization API |
| S62 | Major | The temporary legacy-thinking epoch had no implementable artifact, verification, expiry, or triggering-request behavior | Froze embedded record and fixture paths, closed canonical schemas/digest, exclusive generation and CI verification, startup validation, injected-clock UTC expiry, fixed 409 behavior, and operator recovery |
| S63 | Major | Accepted slow-header connections and aggregate response trailers were outside global resource bounds | Disabled inbound HTTP/2, bounded pre-server accepts/backlog behavior, capped aggregate upstream headers plus trailers, added both header classes to the 491.625 MiB envelope, and required convergence tests |
| S64 | Major | The twofold mutation-overhead inequality was false unless JSON HTML/control escaping was frozen | Disabled HTML escaping, froze UTF-8/control/raw-fragment rules, and required exhaustive byte/rune expansion proof |
| S65 | Major | Absent model-list `limit` could use a smaller upstream default and unknown query keys were discretionary | Absence now normalizes to exact upstream `limit=1000`; duplicate, malformed, cursor, and unknown keys are rejected; both supported forms must match |
| S66 | Major | Provider summary-envelope extraction could accidentally inject reasoning, tools, or provider-specific alternatives | Added closed Anthropic and Codex envelope/status/role/item parsers, exact visible-text concatenation, thinking discard, and exhaustive golden rejection fixtures |
| S67 | Major | Required Phase 0 transport/count/error proofs 5–8 had no failure disposition | Any failure among items 1–12 now blocks the affected implementation and release until fixture lock and design re-review |
| S68 | Minor | Known endpoint `Allow` values were not literal | Froze `POST` for Messages/count and `GET` for model/health/readiness endpoints |
| S69 | Major | Streaming usage could be incorrectly summed across cumulative Anthropic snapshots | Froze last-nondecreasing-value semantics, complete-row suppression on malformed/decreasing/missing-terminal streams, checked arithmetic, and sequence goldens |
| S70 | Major | Pre-acceptance rejection still raced cancellation through a void callback and could write an error after cancellation | Replaced it with atomic closed `recorded|canceled|conflict` results and froze the only result that permits an error response |

No item was deferred. The response-state change supersedes iteration 4's
phase-reading observer API: panic recovery no longer observes and then acts in
separate operations.

## Spec review iteration 6

The sixth full pass tested the new atomicity, memory, and compatibility
contracts as an implementation rather than accepting their intent. It found:

| ID | Severity | Finding | Disposition |
|---|---|---|---|
| S71 | Major | Pre-accept cancellation/conflict had no single owner for the exactly-once rejection event | The coordinator now owns cancellation; every phase decision and event is one atomic operation, noncommitted `CommitResponse` results emit internally, adapters cannot emit again, and `Reject` races to a closed result |
| S72 | Major | The resource formula counted native response metadata but omitted Codex calls allowed by protected slots | Applied the same 1 MiB aggregate metadata cap to Codex, changed the term to `E×(P+D)`, and corrected the conservative default to 495.625 MiB with mixed saturation tests |
| S73 | Major | Fixed compatibility files could neither be safely reprobed nor deleted after expiry without breaking startup/compilation | Replaced them with an always-embedded closed state manifest, content-addressed pair, expected-digest staged install/replacement, runtime cutoff, and terminal valid `legacy_disabled` state |

The 495.625 MiB value is independently recomputed from the formula: 353.125 MiB
of body/mutation/store/observer/discovery/summary buffers, 128.5 MiB for 128
inbound header allowances, and 14 MiB for 12 protected plus two discovery
response-metadata allowances.

## Spec review iteration 7

The protocol/security reviewer completed a fresh whole-document pass after the
iteration-6 amendments and found six remaining implementation traps:

| ID | Severity | Finding | Disposition |
|---|---|---|---|
| S74 | Major | Mandatory `pending` manifest failure created a cycle: Phase 0 needed a proxy before it could create the enabling artifact | Added a narrowly constrained `--phase0-probe` mode with fresh-directory, isolated-port, startup-ID, no-refresh, no-Enterprise, fixture-only guards; normal serve still fails |
| S75 | Major | First-turn restart cleanup could be undone when Claude Code resent the original Codex thinking on the next Anthropic turn | Verified and epoch-valid cleanup now runs on every Anthropic inference, count projection, and source summary, independent of binding, with repeated-turn fixtures |
| S76 | Major | Codex summary parsing simultaneously required exactly one output item and permitted reasoning items | It now requires exactly one assistant message plus zero or more discarded reasoning items in any order and rejects every other item |
| S77 | Major | Native model-list root parsing and emitted envelope shape were not closed | Froze required/optional root keys, duplicate/trailing/type/ID consistency, unknown-root discard, false pagination, and exact merged/local-only members/order |
| S78 | Major | The first-write contract had no result for a normal return without commitment and no exact panic linearization point | Restricted it to explicit `WriteHeader`, marked logical commitment immediately before the underlying call, added deferred before/after-mark rules and `write_failed`/commit-invariant behavior |
| S79 | Major | Unrecovered panic/runtime fatal paths could bypass handler and SIGQUIT privacy controls | Added pre-secret one-time re-exec with exact `GOTRACEBACK=none`, defensive runtime setting, verified zero core limit, fixed panic sentinels, and marker-bearing crash subprocess tests |

No item was deferred. Probe mode is an acceptance harness capability, not a
production startup bypass.

## Spec review iteration 8

The eighth clean-room candidate rejected four last contradictions between the
written abstractions and their real lifecycle/runtime behavior:

| ID | Severity | Finding | Disposition |
|---|---|---|---|
| S80 | Major | `write_failed` recorded its own terminal event but the adapter contract could require a second `Reject` | `CommitResponse` now owns every result event; `Reject` is exclusively pre-invocation, and the uncommitted-return test proves one event and exact release |
| S81 | Major | Repeated restart-marker cleanup contradicted suspended-anchor same-provider byte preservation | Froze mutation order as provenance cleanup, then boundary sanitization, then bridge eligibility; suspension excludes only the independent cleanup and combined fixtures cover all paths |
| S82 | Major | A crash after manifest publication but before stale-file cleanup could make install/disable non-rerunnable | Added a narrow idempotent target-state recovery path that validates referenced/content-addressed bytes, removes only safe unreferenced artifacts, fsyncs each step, and converges under injected crashes |
| S83 | Major | A wrapper around Go `http.Transport` cannot prevent simultaneous retention of separate near-cap HTTP/2 initial and trailer maps | Kept the 1 MiB forwarded aggregate policy, imposed 1 MiB per-block transport caps, budgeted `E_peak=2 MiB`, corrected the default envelope to 509.625 MiB, and required HTTP/2 retained-allocation tests for both providers |

No custom HTTP protocol parser was introduced; the design now describes and
budgets the pinned Go transport's real retention point.

## Spec review iteration 9

The final protocol result from iteration 8 was reconciled as a ninth amendment
pass because its findings arrived after the other two reviewers:

| ID | Severity | Finding | Disposition |
|---|---|---|---|
| S84 | Major | The near-ceiling formula still permitted envelope-sized `encoding/json` copies not represented in memory | Required offset/slice scanners for discovery, summary, schema, and request mutation; added exact span/fixed scratch terms and maximum-payload allocation tests; corrected default to 509.9765625 MiB |
| S85 | Major | Probe-mode wording accidentally forbade the production Anthropic upstream it had to observe | Restricted the loopback rule to listen/bind and Claude base URL, while requiring the fixed production Anthropic upstream and forbidding injected test origins |
| S86 | Minor | Health/readiness query handling was undefined | Both now require no query delimiter and reject bare, empty, or unknown query forms with local 400 plus contract tests |

The scanner amendment consumes 0.3515625 MiB of the prior headroom: two
69,632-byte discovery scratch allocations, two 16 KiB summary scratch
allocations, and twelve 16 KiB protected-request scratch allocations.

## Spec review iteration 10

The state and primary passes then closed the remaining lifecycle ownership and
bootstrap seams:

| ID | Severity | Finding | Disposition |
|---|---|---|---|
| S87 | Major | No component exclusively owned normal post-acceptance `Finished`, risking a double event or stranded gate | Adapters now own only commit/precommit reject; gateway validates outcomes and solely calls normal `Finished` before release; panic/invalid outcome uses atomic recovery termination |
| S88 | Major | Artifact install recovery handled post-manifest crashes but not matching files left before manifest publication | Old-state reruns now accept only exact intended content-addressed `EEXIST` bytes under lock, reject every other dirty artifact, and resume create/fsync/publication with fault tests |
| S89 | Major | Pending-state probe mode required a client key but prohibited every command that could create one | Added controller-owned `probe-run` to create one ephemeral hash in a fresh directory, transfer plaintext only in child memory/environment, zero it, and forbid general key/auth management |
| S90 | Major | A defensive-copy registry API could clone the 5 MiB local catalogue per discovery outside the formula | Replaced list/detail copies with released immutable model views over the one counted pre-encoded catalogue; discovery writes views directly into `G` |
| S91 | Minor | Summary generator prose referred to two bounds although the interface has request, response, and content bounds | Corrected the contract to all three bounds |
| S92 | Minor | Scanner prose contained one duplicated fragment after amendment | Restored the intended summary-scanner, request-scanner, then shared validation sequence |
| S93 | Major | Treating matching pre-manifest `EEXIST` as already fsynced was not durable after a crash between create and fsync | Recovery now no-follow reopens, revalidates, and fsyncs the regular file before publication; symlink/non-regular cases fail closed and crash tests assert the repeated fsync |
| S94 | Major | Gateway-owned `Finished` still needed evidence that an adapter's returned outcome matched its actual observer call | Gateway now supplies a call-scoped tracking observer wrapper, forbids multiple paths, validates the exact closed result/outcome pairing, and routes mismatches through atomic internal termination |
| S95 | Major | Separate native/Pro probe runs discarded the in-memory observations needed to create one compatibility record | One `probe-run --stage` now orchestrates both fresh-directory phases, aggregates only the closed classifications in memory, and atomically stages—but never installs—the reviewed pair and manifest |
| S96 | Major | A crash while writing a final content-addressed artifact could leave a partial name that recovery correctly refused but could not repair | Installer now writes/fsyncs a same-directory temporary inode and publishes without replacement by hard link; recovery removes only closed-form unreferenced temps and tests every write/link/unlink boundary |
| S97 | Major | Immutable registry views did not promise local sort order or exactly-once snapshot release, both required for zero-copy merging and lifetime safety | `Range` is raw-ID ascending and unique; gateway acquires one snapshot and immediately defers release before callbacks on every path, with merge/leak tests |
| S98 | Minor | Cross-validation prose retained a stray word after amendments | Removed the ambiguous fragment |

The memory formula was independently recomputed with `T×P` retained and equals
509.9765625 MiB. Removing that request-scanner term would be the only route to
509.7890625 MiB; the reviewed design does not remove it.

## Spec review iterations 11–12

Two further whole-document passes focused on the new compatibility bootstrap
and publication path rather than assuming normal-process completion:

| ID | Severity | Finding | Disposition |
|---|---|---|---|
| S99 | Minor | Staging prose claimed every failure left no artifact although multi-file emission can fail midway | Validation failure writes none; partial emission is explicitly noninstallable, `--verify` rejects it, and the entire disposable stage is discarded |
| S100 | Major | Manifest publication did not guarantee a destination-local fsynced temp for install/reprobe/disable | All modes now write/revalidate/fsync a same-directory no-follow state temp, atomically rename over `state.json`, fsync the directory, and recover only closed temp names with write/fsync/rename fault tests |
| S101 | Major | A repository still `pending` at/after the epoch-1 cutoff could neither enable expired epoch1 nor reach disabled state | Added locked expected-digest `pending -> legacy_disabled` at/equal/after cutoff, rejected before cutoff, with no artifacts and crash/idempotency tests |
| S102 | Major | Transparent compression rules left internally parsed discovery/summary bodies vulnerable to malformed fallback or unbudgeted decompression | Internal calls now force identity, accept only absent/single identity responses, never decompress, and use local-only/fail-open behavior for gzip/br/duplicate encodings with allocation fixtures |
| S103 | Major | Rewritten model discovery had no closed downstream status/header policy and could relay invalid upstream validators or encodings | Discovery is now a local 200 with exact JSON/no-store/length application headers, no upstream entity metadata/trailers/status, diagnostics-only request ID, and exact success/fallback fixtures |

State/continuity returned zero findings after S95–S98; subsequent amendments
were confined to publication durability and the delayed-release cutoff path.

## Spec review iteration 13

The next protocol pass exercised anchor production against the fixed scanner
allocation and the pre-cutoff failed-proof branch rather than accepting either
as an operator convention:

| ID | Severity | Finding | Disposition |
|---|---|---|---|
| S104 | Major | Sorting arbitrary nested object keys for the anchor could not be implemented inside two passes and fixed 16 KiB scratch without an unstated width limit or hidden allocation | Froze the 16 KiB descriptor/frame/state layout, fixed 768-total and 256-per-object member limits with local pre-dispatch 400 behavior, defined decoded UTF-8 key ordering and duplicate semantics, kept the whole structure inside `T`, and added boundary/allocation goldens |
| S105 | Major | Before cutoff, failed legacy provenance proof offered a documented fresh-conversation stop while `pending -> legacy_disabled` was forbidden, making that branch impossible | Made failed proof a hard pre-cutoff release stop pending design re-review; only the existing at/after-cutoff direct disable transition permits a fresh-conversation-only release |

No configurable memory term was added: all descriptors, parser frames, and
comparison state occupy the existing request-scanner `T` exactly.

## Spec review iteration 14

The protocol reviewer then followed a real streaming request through the
internally generated discovery/summary calls:

| ID | Severity | Finding | Disposition |
|---|---|---|---|
| S106 | Major | Internal discovery and summary overrode only `Accept-Encoding`, so a streaming caller's `Accept`, range/conditional/idempotency headers, or arbitrary extensions could change internal response semantics | Added a closed internal-request builder that copies only validated Anthropic auth/capabilities and optional bounded user agent; forces JSON content/accept plus identity encoding; omits all other caller headers; and added exact streaming/range/conditional/idempotency fixtures |

Transparent inference, count, and detail retain their previously reviewed
open-ended end-to-end forwarding contract; the restriction applies only to
bodies parsed internally by the proxy.

## Spec review iteration 15

The state reviewer traced the closed header builder through both provider
directions and legacy-build matching:

| ID | Severity | Finding | Disposition |
|---|---|---|---|
| S107 | Major | Rejecting an optional malformed/duplicate user agent only when a provider switch generated a summary violated fail-open handoff and made identical requests route-dependent | Invalid, duplicate, or oversized user agent is now omitted from internal calls; it merely prevents exact legacy-build matching, and only an actually ambiguous legacy thinking block can trigger the compatibility 409 |
| S108 | Major | Referring to all provider-summary calls could permit the Anthropic caller-header builder to leak OAuth/capability headers into a Codex-source summary | Restricted the builder to Anthropic discovery and Anthropic-source summary; Codex-source summary ignores the native view and constructs only committed-source internal credentials, with two-direction isolation fixtures |

## Spec review iteration 16 — zero-finding gate

The protocol/security, state/continuity, and storage/delivery reviewers each
performed a fresh whole-document pass against R1–R14 after S107–S108. The
primary pass independently rechecked internal consistency, stale ambiguity,
the exact retained-buffer arithmetic, and diff hygiene. All four passes
returned **zero unresolved actionable findings** for the exact specification
whose SHA-256 is:

```text
ebe50b21bda5d5ac50ddf08f577108085acc33758b6636d0c0cc039f21920f86
```

This closes the specification-review gate. Any later specification edit
invalidates this hash and requires another whole-document R1–R14 pass before
implementation.

## Implementation-plan review contract

The plan will be reviewed independently from the design. A plan-review pass is
successful only when every criterion below is satisfied by concrete tasks,
paths, commands, and gates and there are no unresolved actionable findings.
The same Blocker/Major/Minor definitions and exact-disposition requirement used
for the specification apply.

### P1. Authority and traceability

- Every approved decision and every normative section of the frozen spec maps
  to at least one implementation task and one acceptance check.
- The plan does not silently revive superseded Codex-only or source-plan
  behavior.
- No task weakens a fail-closed, privacy, isolation, or resource invariant.

### P2. Dependency order and critical path

- Phase 0 compatibility proof, review, and installation precede dependent
  implementation and have explicit hard-stop behavior.
- Shared contracts, schema, and import-DAG checks land before parallel lanes.
- Gateway, transition, runtime composition, and live acceptance begin only
  after their actual prerequisites are green.

### P3. File ownership and parallel safety

- Every task names exact created/modified files and a single integration owner.
- Parallel lanes do not edit the same files or race schema/interface changes.
- Shared-file edits, generated artifacts, conflict resolution, and final
  integration remain primary-owned.

### P4. Interface and data-model completeness

- All frozen interfaces, enum validation, ownership/lifetime rules, migration
  columns, compatibility schemas, and wire shapes have explicit construction
  tasks and compile-time or contract tests.
- No plan step relies on an unnamed callback, implicit global, or future design
  choice.

### P5. Test-first executability

- Each behavior task starts with a named failing test or compile-only assertion,
  gives an exact focused red command, implements the smallest behavior, and
  gives the exact green command.
- Expected red causes are distinguished from infrastructure failures.
- Fixtures are deterministic, bounded, secret-free, and identified by path.

### P6. Failure, race, and resource evidence

- The plan covers malformed inputs, cancellation, panic boundaries, partial
  writes, crashes, concurrency, retry, leak convergence, and allocation bounds.
- The reviewed 512 MiB formula and every semaphore/listener/store limit receive
  executable evidence rather than prose-only checks.

### P7. Security and privacy evidence

- Header/credential isolation, redirects/proxies, startup crash behavior,
  source-auth immutability, file permissions, Sentry, logs, dumps, fixtures,
  and secret scans all have explicit negative tests.
- Live commands never place secrets in arguments, repository files, snapshots,
  shell history, or global Claude/Codex settings.

### P8. Persistence and recovery

- Migration 12 preflight/transaction/rollback, compatibility publication,
  crash recovery, pruning, downgrade limits, and operator backup/restore are
  ordered and tested.
- Every material on-disk mutation has a recoverable checkpoint and idempotent
  rerun story.

### P9. Wire and client compatibility

- Messages, streaming, count, discovery, detail, health, readiness, native
  errors, headers, trailers, compression, and model aliases have golden or
  integration coverage.
- Claude Code discovery, `/model`, autocompaction/context behavior, streaming,
  and real tool continuation appear in live acceptance.

### P10. Live-test authorization and containment

- All live work uses command-scoped variables, a fresh `0700` data directory,
  a free loopback port other than `10001`, a startup-ID handshake, bounded
  attempts, and cleanup.
- Pro carries live Codex regression; Enterprise inference count is exactly
  zero; native Claude calls use only the credential already supplied by the
  launched Claude Code process.

### P11. Observability and operator usability

- Provider-aware usage, exact CLI output, readiness, sanitized diagnostics,
  startup identity, retention, docs, rollback, and troubleshooting are each
  implemented and verified before completion.
- Optional diagnostics failure cannot affect provider response behavior.

### P12. Checkpoints and reversibility

- Each coherent green slice ends in a named local commit and no push.
- The plan specifies when to back up the database/artifacts, how to abandon a
  failed live stage, and which rollback limitations must be documented.

### P13. Completion oracle

- Formatting, vet, unit, contract, integration, race, repeated concurrency,
  allocation, cancellation, leak, crash, secret-scan, and live acceptance
  commands are exact and ordered.
- Final success requires fresh evidence; cached or historical results cannot
  satisfy the completion gate.

### P14. Ambiguity, scope, and future-change resistance

- No step contains placeholders such as “wire up,” “handle errors,” or “test as
  needed” without enumerating the behavior and proof.
- Deferred features remain explicit; likely future model/header/client changes
  fail safely without broadening v1.
- A later spec edit or source-plan change invalidates the mapped plan section
  and triggers targeted plus whole-plan re-review before execution continues.

## Plan review iteration 1

Three independent whole-plan passes and the primary traceability pass found the
following execution gaps. None was deferred:

| ID | Severity | Criteria | Finding | Disposition |
|---|---|---|---|---|
| P001 | Blocker | P1/P7/P10/P14 | Existing live acceptance still exposed Enterprise-pinned, retry, and overflow scenarios despite the new plan promising zero Enterprise inference | Added a pre-oracle hermetic harness task that removes/hard-disables every live Enterprise/overflow entry point and an ordinary-build scanner that proves the sole armed path is native plus hard-pinned Pro |
| P002 | Major | P2/P3 | The advertised parallel gate did not freeze migration DDL and allowed lanes to touch the same Codex/surface files in one worktree | Moved exact DDL and concrete skeletons into the primary gate; required isolated sibling worktrees/cherry-picks; kept Codex integration primary-owned and meter work dependent on the migration |
| P003 | Major | P4/P5 | The contract gate could neither assert the required concrete types nor satisfy its no-placeholder wording | Added safe compiling concrete skeletons, real interface assertions, exact DDL contract, and a final post-implementation aggregate assertion |
| P004 | Major | P5/P9 | Phase 0 had no deterministic item-1-through-12 matrix and could use a marker codec different from production | Added named fake-client/provider tests for every item and failure, moved the shared marker codec/golden to Task 1, and made probe/adapter/cleanup consume it |
| P005 | Major | P2/P10/P13 | Final review occurred before acceptance-controller code was written | Split hermetic harness construction before the uncached oracle from an evidence-only live task after it; any later code change returns to the oracle |
| P006 | Major | P5 | Several red steps failed because a package/symbol was absent, contradicting the plan's own behavioral-red rule | Required compiling safe API skeletons first and assertion-based reds; only named compile-contract diagnostics may fail compilation |
| P007 | Major | P3/P12/P13 | Broad staging and an unconditional empty final commit could capture user work or fail on a clean tree | Made each Files list the exact staging allowlist, forbade directory-wide staging/`git add -A`, and replaced the final commit with a clean-porcelain gate plus scoped remediation commits |
| P008 | Major | P6 | Cleanup after every acquired resource was prose-only | Added a cross-package injected-panic matrix for every gate/pin/semaphore/body/reservation/buffer/connection/snapshot with race, exact-release, zeroing, goroutine, and FD evidence |
| P009 | Major | P2/P4/P9 | Marker provenance was implemented after Phase 0 and the Codex adapter needed it | Moved codec/goldens to Task 1 and added unpinned thinking tests with and without encrypted continuity |
| P010 | Major | P2/P5/P13 | Gateway count tests claimed concrete transition purity before the coordinator existed | Limited gateway tests to delegation/release and moved the full eight-case count projection, cleanup, bridge, and state-purity matrix to Task 14 |
| P011 | Major | P2/P6/P8 | Coordinator capacity acquisition order, exhaustion, fail-open, and panic release had no executable evidence | Added barriered capacity/acquisition-order tests for handoff, source, and target slots under cancel/panic/exhaustion and race repetition |
| P012 | Minor | P4/P6 | Release tests did not prove total cross-layer order | Added a gateway event-log matrix proving terminalization, prepared release, snapshot release, and outer body invalidation in exact once-only order |
| P013 | Major | P1/P3/P4/P11 | Provider-aware meter/diagnostic package work had no owner for HTTP/gateway/adapter/coordinator/CLI integration | Kept Task 7 package-local and added primary-owned Task-15 end-to-end persistence, CLI, audit, runtime-log, Sentry, and summary-source attribution tests |
| P014 | Major | P6/P14 | The temporary request-body reread bridge had no deletion gate | Task 11 now deletes it and proves one outer read, no second full-body copy, and exact clone zero/release on pinned and unpinned paths |
| P015 | Major | P5/P7/P10/P13 | Both live gates lacked literal commands, named scenario drivers, pre-install secret scanning, and complete stop ranges | Added a bounded PTY scenario driver, exact Phase 0/live commands and arming variables, stage-aware pre-install scans, append-only evidence, validated cleanup, and Tasks 5–19 hard stop |
| P016 | Major | P8/P12/P13 | Backup/restore was documentation-only | Added an executable stopped-backup/restore contract with v11 DB/WAL/SHM/key/artifact hashes/modes and proof that a prior opener sees only the restored pre-v12 directory |
| P017 | Major | P8/P14 | Migration rollback overclaimed byte-identical WAL/SHM behavior and did not close the write-capable preflight seam | Froze a read-only/query-only preflight connection before the WAL DSN, then one locked write transaction; split byte identity for preflight rejection from logical digest/schema/ledger equality for transactional rollback |
| P018 | Major | P5/P13 | Verification target recipes were discretionary | Added literal package lists, regexes, race/count settings, uncached behavior, fixture/migration/secret targets, and a sequential non-live-only `verify` recipe |
| P019 | Major | P7/P10 | The probe claimed it could zero plaintext after putting immutable Go strings in `exec.Cmd.Env` | Changed client-key issuance to owned bytes and introduced an anonymous-pipe launcher whose environment memory belongs only to the exec'd child; parent buffers are destroyed and all pipe/process paths are tested |
| P020 | Major | P9/P10 | A print-mode Claude command could not prove real interactive `/model` behavior | Replaced it with a bounded PTY-driven interactive Claude scenario for both Phase 0 and final acceptance, with only one explicitly approved synthetic tool permission; P021 subsequently corrected the exact OAuth-preserving invocation |

## Plan review iteration 2

The storage/delivery reviewer checked the drafted PTY command against the
installed Claude Code CLI before accepting the live gate:

| ID | Severity | Criteria | Finding | Disposition |
|---|---|---|---|---|
| P021 | Blocker | P5/P9/P10 | Installed Claude Code 2.1.273 documents `--bare` as bypassing OAuth/keychain and accepting only API-key authentication, making the required saved-subscription OAuth discovery/native proof impossible | Replaced both live commands with plain interactive `claude`; added a CLI-contract fixture and guards rejecting `--bare`, API-key/auth-token overrides, and broad permission bypass before either live gate |

The same three whole-plan passes then traced the revised live commands,
provider-operation seams, task ownership, and completion oracle. The following
remaining findings were all amended rather than deferred:

| ID | Severity | Criteria | Finding | Disposition |
|---|---|---|---|---|
| P022 | Blocker | P1/P7/P10 | The plan still implied that an anonymous-pipe launcher could hide the `cdx_` value from same-user process-environment inspection, and an external `shasum` opened the auth source outside the hardened controller | Narrowed the invariant to no argv/log/file/history exposure, explicitly documented same-user command-environment visibility, removed the external auth read, and made the hardened controller return only a closed source-identity classification |
| P023 | Major | P2/P3/P5 | Replacing `Issued.Plaintext` with bytes would break existing callers before the live gate | Preserved the existing non-live API, added a distinct destroyable `IssueSecret` API for Phase 0/acceptance, added legacy-caller and destruction tests, and required a full repository test before live work |
| P024 | Major | P2/P5/P10 | The Claude CLI semantic validator was scheduled after Phase 0 already invoked Claude | Moved one shared validator and exact nonsecret 2.1.273 help fixture into Task 3; Phase 0 and acceptance reuse it and reject unsafe flags/environment before live launch |
| P025 | Major | P8/P10/P12/P13 | Phase 0 lacked phase-aware abandonment and interrupted-install recovery | Added one reviewed `set -euo pipefail` wrapper with immediate traps, process-group reap before pre-install discard, internally verified auth identity, a fsynced install-started boundary, retained recovery stage after that boundary, and idempotent convergence/finalization commands |
| P026 | Major | P2/P7/P10 | Secret-handling Phase 0 code and captured artifacts could be used before an independent review | Added a zero-finding Task-3 protocol/security gate before live use and a second independent closed-artifact review before installation, recorded in a separate execution-review artifact so frozen plan-review hashes do not drift |
| P027 | Major | P3/P12/P14 | Commit steps still contained non-executable staging comments | Added a tested `scripts/stage-exact.sh` with a closed task/path map, exact cached-set comparison, checkpoint-aware unexpected-change rejection, and digest-derived Task-4 generated paths; every commit invokes it literally |
| P028 | Major | P5/P10/P13 | The tagged live acceptance entry point was first compiled only by the paid command | Added unarmed tagged compile commands to Tasks 17–19, hermetic injected entry-point wiring tests, and a no-live-work initializer assertion |
| P029 | Major | P7/P10/P13 | Final live data and terminal buffers were deleted before the claimed secret evidence was checked | Required in-controller pre-delete scans of both data trees, SQLite/WAL/SHM, diagnostics, and bounded child output, followed by zero/delete, with canaries proving scan-before-cleanup and failure on detection |
| P030 | Major | P14 | Only the specification hash was an ongoing drift stop | Task 0 now records and recomputes exact final spec, plan, review, and every authoritative source-plan hash; the test reruns before Tasks 4, 5, 18, and 19 and any mismatch triggers targeted plus whole-plan review |
| P031 | Major | P4/P9 | Transport negatives did not enumerate the complete request/response wire policy | Task 10A now names exact fixture files and covers dynamic connection nominations, request trailers/encodings, every response denylist member, H1/H2 trailers, and preserved 3xx status/body with redirect targets stripped |
| P032 | Major | P2/P3/P4/P5 | Summary generators were scheduled before the fixed-memory scanner/mutator needed to build their exact source requests | Split Task 10 into isolated transport 10A, Codex parity 10B, and primary-owned scanner/schema/source-projection 10C; Task 11 then tests complete outgoing source-summary requests and ownership |
| P033 | Major | P4/P5/P9 | Discovery, detail, and count dispatch depended on unnamed provider-neutral contracts, and count could be routed through inference observer semantics | Task 5 now freezes owned native discovery, native detail, and observer-free provider-count contracts with capacity/release rules and concrete assertions; Tasks 10–12 implement and consume them |
| P034 | Major | P4/P6 | One gateway lifecycle chain incorrectly required `Finished` or panic termination for valid reject/cancel paths | Replaced it with path-specific accepted, returned-terminal rejection, observer-cancel, and internal-panic sequences, each followed by the same exactly-once prepared/snapshot/body release order |
| P035 | Major | P8/P14 | Migration preflight overclaimed byte identity for ephemeral SQLite SHM state | Limited preflight byte identity to the primary DB and pre-existing durable WAL, explicitly permitted SHM lifecycle changes, and retained schema/index/ledger/count/framed-digest equality after the write transaction begins |
| P036 | Major | P3/P5/P12 | The Anthropic lane had no actual isolated commit and used a directory placeholder for fixtures | Split 10A into one exact-file, focused-test lane commit; primary 10B applies Codex parity in a separate commit, and every fixture filename is enumerated |
| P037 | Major | P13 | `test-repeat`'s regex silently omitted required transition and transport tests | Removed the regex so all tests in the concurrency-sensitive packages run under race detection 50 times |
| P038 | Major | P8/P11/P13 | The backup contract claimed live-copy rejection while prescribing only `cp -pR` | Added a process-held exclusive data-directory lock and exact `codex-proxy data backup/restore` helpers with no-follow manifests, fsync/atomic publication, live-holder refusal, and corrupt/partial rejection |
| P039 | Minor | P12/P14 | The final gate said every task was committed although Task 18 is intentionally evidence-only | Required scoped commits only for tasks that change files and made Task 18 end at a clean-tree gate without an empty commit |

## Plan review iteration 3

The three reviewers re-read the complete amended plan rather than limiting
their checks to prior dispositions. They found the following additional
execution-level gaps; all were amended in the next candidate:

| ID | Severity | Criteria | Finding | Disposition |
|---|---|---|---|---|
| P040 | Major | P1/P4/P5/P9 | The normative absent-session stateless route was only implicit | Added explicit native/Codex inference and count tests proving normal dispatch with no state-store entry, gate, pin, binding, pending state, summary, bridge, generation, TTL, or LRU mutation; P053 later finalized coordinator/projector ownership |
| P041 | Major | P4/P5/P6/P14 | Task 10C and Task 11 both appeared to own a request-sized summary clone | Made 10C a fixed-scratch no-clone span projector into the summary generator's sole owned final builder, clarified prior-versus-candidate bridge behavior and cleanup, and added an exact projection red/green command |
| P042 | Major | P4/P6 | The lifecycle matrix treated all cancellation as pre-accept and omitted required post-accept `Finished(PostClientCanceled)` | Split pre-accept watcher terminalization from post-accept accepted cancellation/stream outcomes and added both commit/cancel race orders plus release sequencing |
| P043 | Major | P4/P6/P13 | Abstract capacity fakes did not prove concrete inference/count/detail/summary operations shared normal provider pools | Added concrete per-provider/subscription pool-identity tests in Task 11 and a real-constructor mixed-saturation plus full retained-envelope test in Task 15; discovery remains on its dedicated pool |
| P044 | Major | P2/P3/P7/P12/P14 | The independent pre-live review modified a file after Task 3's commit, so Task 4 could not start clean; rejection recovery had the same gap | Added a scoped Task 3R review-only commit and clean gate, plus a sanitized `4-review-reject` commit before discard/return on rejected staged artifacts |
| P045 | Major | P4/P8/P11/P12/P14 | An in-directory data lock could be renamed away during atomic restore | Froze one no-follow `0600` same-parent sidecar derived from canonical DATA_DIR, acquired before inspection and held across swap and parent fsync, with cross-process barriers before/during/after restore |
| P046 | Major | P1/P4/P8/P11/P14 | Backup mixed DATA_DIR, external configuration, and embedded compatibility rollback domains and lacked literal CLI grammar | Froze exact backup/restore flags/exits; archived every present complete-DATA_DIR entry including WAL/SHM; excluded external config, Claude settings, embedded artifacts, and the lock sidecar; documented those rollback domains separately |
| P047 | Major | P5/P6/P8/P12/P13 | New lock/backup/CLI tests were not executed before their commits and tracked-only formatting skipped new Go files | Added compiling stubs, focused red/green/race commands in Tasks 15–16, a complete task-local test before commit, and a NUL-safe cached-plus-untracked formatting recipe |
| P048 | Major | P5/P7/P10/P12/P13/P14 | Task 19 had no reviewed operation that created the evidence it was required to commit | Added a canonical closed live-evidence schema and capture/verify/append/finalize lifecycle, post-append secret scan, exact wrapper/paid subprocess, and post-commit stage deletion |
| P049 | Major | P5/P6/P9/P13 | Task 10B lacked an executable red and the Codex HTTP/2 simultaneous header/trailer 2 MiB retention proof; 10C's projection red was not run | Added exact focused red/green commands and the Codex simultaneous near-cap allocation test; 10C now runs its fixed-invalid projection red before implementation |
| P050 | Major | P1/P7/P9/P13 | Redirect-target stripping and optional user-agent behavior lacked the frozen adversarial matrices | Added a redirect-following downstream client with three credential canaries and zero attacker requests, plus same/switched × absent/invalid/duplicate UA × ordinary/ambiguous-legacy fixtures with only the exact legacy 409 |
| P051 | Major | P1/P7/P13 | No task owned the ordinary-build no-pprof/no-dump invariant | Added a production import/route debug-surface test to Task 2 and the final privacy scan, rejecting pprof/profile/trace/dump registration and endpoints |
| P052 | Major | P1/P5/P11/P12/P14 | Operator docs lacked the protected Claude-settings preimage and exact rollback, and maintenance behavior was described before its red | Added a tested read-only protected preimage/verify/restore helper, exact manual-only migration and field-preserving rollback, and reordered maintenance work to compiling stubs, focused red, implementation, identical green |

## Plan review iteration 4

The next whole-plan pass followed the newly added maintenance and evidence
protocols through failure/recovery rather than accepting their happy paths:

| ID | Severity | Criteria | Finding | Disposition |
|---|---|---|---|---|
| P053 | Major | P1/P2/P4/P5/P6/P9/P14 | Absent-session dispatch bypassed the coordinator and left marker cleanup, count clone ownership, and commit observation unnamed | Froze a pure stateless projector before Task 12, kept exactly one coordinator call for all inference/count requests, and made absent-session coordinator branches return normal observer/release wrappers with zero store/state operations |
| P054 | Major | P2/P8/P10/P12/P14 | Task 4 forced voluntary pre-review abandonment through the reviewer-rejection commit path | Split reviewer rejection (append, scoped review commit, discard) from ordinary pre-install abandonment (direct closed discard and clean gate) |
| P055 | Major | P5/P7/P11/P12/P13 | Task 2 and Task 15 did not rerun all their named behavioral reds green before commit | Added exact command-package privacy/bootstrap green commands and exact post-composition readiness/integration green reruns before the respective commits |
| P056 | Major | P8/P11/P12/P14 | The stable sidecar could not detect a first-upgrade legacy process that did not implement the lock | Qualified it as a cooperative oracle, added exact PID/listener/lsof stopped-process checks, repeated open-handle validation inside backup, and added a non-locking legacy SQLite holder refusal fixture |
| P057 | Major | P5/P8/P11/P12/P14 | Backup could inspect the source through a migration-opening store and silently cross the forward-only boundary | Forbade normal store/write-capable opens, read schema only from the staged copy, compared source schema/ledger/DB/WAL identity, preserved the SHM caveat, and proved the prior binary still opens the original |
| P058 | Major | P4/P7/P8/P11/P12/P14 | Claude-settings restore lacked durable CAS publication and recoverable prior-absence handling | Added expected-current digest/absence checks, destination-local no-follow temp/fsync/revalidation, quarantine, atomic rename, parent fsync, recovery manifest, and injected failure/TOCTOU/concurrent-change tests |
| P059 | Major | P6/P8/P12/P13 | The final oracle did not freshly repeat migration/lock/backup concurrency after integration | Added an uncached Task-18 race command repeating migration, lock, backup, restore, and stopped-backup contracts 20 times before final review |
| P060 | Major | P5/P8/P10/P12/P13/P14 | Live evidence was appended before the final oracle and had no abandon, exact rollback, or commit-tree proof | Moved the full oracle before append; added verified rollback/abandon operations, exact unstage recovery, post-append focused checks, and finalize proof that the intended commit tree is precisely prior bytes plus the canonical record |

## Plan review iteration 5

The independent protocol, state, and storage/delivery reviewers traced the
fourth candidate through stateless translation, count lifetimes, Phase 0
approval, stopped backup, and Claude-settings recovery. Seven unique findings
remained; none was deferred:

| ID | Severity | Criteria | Finding | Disposition |
|---|---|---|---|---|
| P061 | Major | P1/P4/P9/P14 | Stateless projection still allowed generic boundary-thinking and legacy cleanup even though an absent session has no committed source provider | Replaced it with a closed target matrix: Anthropic removes only cryptographically verified `cdxp1`, preserves every unverified native opaque/redacted block byte-identically, and rejects ambiguous legacy input; Codex preserves the body for its existing no-continuity adapter policy and uses the same fixed ambiguity rejection; inference/count and clone/no-clone cases are exact |
| P062 | Major | P8/P12/P14 | A successful Phase 0 artifact review mutated the review record before install but had no clean approval checkpoint or post-approval abandonment recovery | Added the exact-map `4-review-approve` scoped commit, clean-tree gate, and voluntary/crash abandonment paths after approval but before installation |
| P063 | Major | P1/P4/P6/P9/P14 | Count dispatch did not keep its one registry snapshot and borrowed selection alive through projection, provider capacity, and every callback/outcome | Froze the exact present/absent native/Codex event order from snapshot acquisition and immediate defer through provider release, projection release, snapshot release, and outer-body invalidation for success, error, cancellation, and panic |
| P064 | Major | P8/P11/P12/P14 | Backup permitted source SHM variance and compared only selected database artifacts despite never opening source SQLite | Required byte-identical canonical pre/post inventories of the root and every directory/file, including SHM, keys, logs, and diagnostics; any presence, metadata, or byte change discards the stage as `data_dir_busy` |
| P065 | Major | P4/P5/P8/P11/P14 | The first-upgrade `lsof` preflight lacked exact input, parser, status/output, unavailable, and exit behavior | Froze no-follow verified inputs, optional-sidecar inclusion, `/usr/sbin/lsof -F0` parsing, exact clear/busy/unavailable classifications, exit 4 `data_dir_busy`, exit 6 `preflight_unavailable`, and the complete result/malformed/tool/permission fixture matrix |
| P066 | Major | P4/P5/P8/P12/P14 | The backup manifest was descriptive rather than a byte-exact executable archive format | Added a v1 golden and froze root layout, schema/key order, compact-LF canonical JSON, raw path encoding and sorting, kind metadata, digest framing, limits, collision/duplicate rules, manifest exclusion, and strict unknown/noncanonical rejection |
| P067 | Major | P3/P4/P5/P7/P8/P11/P12/P14 | The protected Claude-settings CAS/recovery protocol was assigned to shell logic and required an operator-supplied post-edit digest | Added a concrete Go package/command and golden recovery manifest, reduced the shell to an argv-preserving exec wrapper, and added an atomic one-time `seal-current` operation whose protected identity/digest is the sole restore CAS input |

## Plan review iteration 6

All three reviewers reread the complete candidate at SHA-256
`dfa95e0c78adce5b9a5dcc61245854d272554328d215381325d63a5ebc38a32c`.
They found seven unique remaining gaps after overlap consolidation; none was
deferred:

| ID | Severity | Criteria | Finding | Disposition |
|---|---|---|---|---|
| P068 | Blocker | P1/P2/P7/P10/P13 | The live tagged test process and raw-output sanitizer could handle real auth/output before Task 2's crash-privacy bootstrap | Added a live-tagged `TestMain` and sanitizer-main first-action shared bootstrap, protected both pipeline processes, forbade sensitive package-init work, and added panic/fatal/SIGQUIT/core/raw-canary subprocess proofs |
| P069 | Major | P2/P7/P8/P10/P12/P14 | The committed Phase 0 approval digests were not cryptographically bound to the stage accepted by install or recovery | Required installer/recovery to resolve the approval commit, verify all three reviewed digests under repository/stage locks and stable FDs immediately before mutation, and reject valid-stage substitution, approval substitution, and TOCTOU |
| P070 | Major | P1/P8/P11/P12/P14 | Backup compared source before/after but never proved the unopened publication bytes equal the stopped source; SQLite inspection could mutate the staged SHM | Required source A, source B, and publication P inventories to be identical, moved SQLite inspection to a separately verified disposable clone, rechecks P before publication, and added staged-SHM, torn-copy, and A-to-B-to-A race tests |
| P071 | Major | P4/P5/P7/P8/P11/P12/P14 | The protected settings backup and restore-recovery formats/state machine were not fully defined and one unconditional restore sequence contradicted absent-file cases | Froze captured/sealed backup layouts and six goldens, exact lock/stage/seal publication, strict bounds/unknown-file policy, seven recovery-state goldens, fixed destination-local names/phases, the full present/absent four-state matrix, durable intent, crash convergence, owner/mode restoration, and zero-residual cleanup |
| P072 | Major | P6/P8/P10/P13 | The final fresh oracle did not repeat settings recovery and guarded acceptance concurrency/crash suites after integration | Added complete-package race repetitions at count 20 for settings backup/command and unarmed live-tagged acceptance/controller/sanitizer packages; any later edit restarts the oracle |
| P073 | Major | P2/P8/P14 | Task 4 could treat the intact old compatibility state as successful installation and proceed to evidence/Task 5 | Reclassified old state as retry/rollback only and required successful installer return, approved target-state digest equality, and full referenced-artifact verification before evidence or later work |
| P074 | Major | P8/P12/P14 | Phase 0 evidence used direct append and weak finalize semantics, with no partial-append rollback or commit-tree proof | Added prior-prefix digest/length capture, atomic temp/rename append, exact rollback, crash-idempotent installation rollback and stage abandonment, and finalizer proof of the approval parent plus exact artifact/evidence commit tree |
| P075 | Major | P1/P7/P10/P13 | Even after bootstrapping the tagged test and sanitizer binaries, a paid `go test | go run` pipeline would place unbootstrapped Go tool processes around sensitive stderr/stdin | Required unarmed precompilation into a verified owner-only executable stage and changed the paid pipeline to execute only the bootstrapped test and sanitizer binaries directly; cleanup and shell-contract tests reject toolchain intermediaries |

## Plan review iteration 7

All three reviewers reread candidate SHA-256
`9cd50cd4dca10b8496bcc8f788e3d210f5ec8544910ba5ddbaaeda54a574b6c1`.
The non-settings changes from P068–P075 traced cleanly; three settings-specific
gaps remained and were all amended:

| ID | Severity | Criteria | Finding | Disposition |
|---|---|---|---|---|
| P076 | Major | P7/P8/P11/P14 | Advisory helper locks could not make a path-identity check atomic against noncooperating Claude/login/editor writers, so the plan overclaimed concurrent-change safety | Made capture, seal, and restore explicit offline maintenance with a mandatory flag, exact stopped-writer runbook, repeated process/lsof checks, fixed failures, and no concurrency-safety claim outside that precondition; active-conversation provider switching remains restart-free after migration |
| P077 | Major | P6/P7/P13 | The credential-bearing `claude-settings-preimage` executable lacked the shared pre-secret crash bootstrap and canary subprocess proof | Required first-statement shared bootstrap, traceback/core/SIGQUIT/panic protections, cleanup only after buffer zeroing, an exact crash-privacy test in Task 16, and fresh full-package race repetition in Task 18 |
| P078 | Blocker | P3/P8/P11/P14 | Capture/seal locked only a backup path while restore used a separate domain; backup B could miss backup A's crashed same-settings transaction and capture a transient absence/quarantine | Added one stable lock keyed only by canonical settings path, fixed path-before-backup lock ordering, a closed same-path recovery namespace carrying the original backup path, recovery-before-new-work across backups, intent-before-temp semantics, nine phase goldens, and cross-backup/barrier/crash tests |

## Plan review iteration 8

All three reviewers reread candidate SHA-256
`b488d23e120864b0c2af8f5f513b8097bb8a7f17c94eb59f8c9ea749af90f53e`.
Two unique crash-privacy/recovery gaps remained; all other prior dispositions
traced cleanly:

| ID | Severity | Criteria | Finding | Disposition |
|---|---|---|---|---|
| P079 | Major | P5/P7/P8/P11/P12/P14 | Partial capture/seal/recovery scratch left by a crash was classified as an invalid orphan, permanently blocking the very retry/recovery path promised for every write boundary | Defined a metadata-and-name-only trusted-scratch class under stable locks, phase-scoped partial-temp removal, exact `.json.next` promotion/discard/rebuild rules with authoritative-state checks, parent fsync, and kill/restart convergence tests at every manifest/temp write boundary |
| P080 | Major | P6/P7/P10/P13 | The live artifact `TestSecretScan` process could hold discovered auth/provider/terminal bytes without the shared crash-privacy bootstrap | Added a first-statement bootstrapped `internal/security` TestMain, static no-sensitive-init proof, fixed scanner errors, post-zero signal teardown, canary panic/fatal/SIGQUIT/core subprocess tests before Phase 0, pre-live reviewer scope, and fresh Task-18 race repetition |

## Plan review iteration 9

The state/concurrency reviewer returned zero findings on candidate SHA-256
`769da751376a0dc645ac56febd264ec1c8b79028122272fbd24823a8638eef3e`.
The protocol and storage reviewers found two remaining execution gaps; both
were amended:

| ID | Severity | Criteria | Finding | Disposition |
|---|---|---|---|---|
| P081 | Major | P4/P5/P11/P14 | The offline writer check named `pgrep` without executable matching, PID/output grammar, or false-match rules, so it could miss Claude.app helpers or reject the helper/repository itself | Replaced `pgrep`/argv matching with a bounded injected Darwin kernel process snapshot, exact closed names and component-aware executable paths, precise PID/error/vanish/overflow behavior, self-only exclusion, no retained argv, and real process fixtures at every barrier |
| P082 | Major | P6/P7/P10/P13 | A bootstrapped TestMain still could not protect a live scanner because Go's testing runner itself recovers test panics and prints `debug.Stack` | Replaced every live-stage `go test` reader with a production scanner and directly executed precompiled bootstrapped command, fixed top-level output, retained verified binaries built before live stages, wrapper/finalizer cleanup, exact crash canaries, and fresh Task-18 command coverage |

## Plan review iteration 10

The state/concurrency reviewer returned zero findings on candidate SHA-256
`0186ed36633d81db12f9bc5afc6058538031f6bf7e7f6d0cc5231cbf60985935`.
The protocol and storage reviewers found two executable-contract gaps; both
were amended:

| ID | Severity | Criteria | Finding | Disposition |
|---|---|---|---|---|
| P083 | Major | P5/P7/P10/P13/P14 | Phase 0 required scanning retained child output, but literal scanner calls omitted it and passed one relative path despite the canonical grammar | Bound child-output path/device/inode/owner/mode into closed capture state; made the wrapper revalidate and automatically supply it to the prebuilt scanner; canonicalized the command contract at the physical repo root; and added omission/substitution/failure/cleanup tests |
| P084 | Major | P3/P5/P11/P14 | The Darwin kernel process inspector had no build-tagged files in Task 16's closed staging allowlist and would break non-Darwin builds | Added platform-neutral injection plus explicit Darwin implementation/test and fail-closed other-platform files, documented the helper limitation, and added Task-16 and final-oracle Linux cross-build gates |

## Plan review iteration 11

The state/concurrency reviewer returned zero findings on candidate SHA-256
`0e507fbfb260dcebbe4ce5a5dbcc309a9dfb764b4c7ea4395f9b7db95807279b`.
The protocol and storage/delivery reviewers found three execution blockers;
Priyesh directed that low/medium findings no longer prolong review, but these
material secret-retention and target-host path failures were amended before
implementation:

| ID | Severity | Criteria | Finding | Disposition |
|---|---|---|---|---|
| P085 | Major | P1/P7/P8/P10/P14 | Phase 0 retained raw child output through review/install and even retained it after a positive secret scan, contradicting the frozen closed-classification-only boundary | Moved bounded child-output scanning into the bootstrapped controller before stage emission; only a closed classification survives, buffers and both data trees are zeroed/deleted before capture returns, detection makes the stage noninstallable, and crash/positive-detection tests prove zero residual raw output |
| P086 | Minor | P5/P13/P14 | Literal scanner calls passed logical `$PWD` despite requiring canonical physical paths | Bound `gateway_repo_root="$(pwd -P)"` at each shell, used it in every scanner call, and added symlinked-CWD wrapper coverage |
| P087 | Blocker | P5/P7/P10/P12/P13/P14 | Retained stages used `/tmp` while scanners required canonical paths; on Darwin `/tmp` aliases `/private/tmp`, so the reviewed workflow could not pass both grammars | Froze `/private/tmp` as the verified physical no-symlink temp parent for Phase 0, live evidence, executables, and temporary roots; aliases are rejected before publication and Darwin fixtures cover canonical arguments, substitution, and later-shell recovery |

Priyesh accepted the amended plan for execution without another low/medium
review cycle. The review-gate candidate before the required execution-preflight
scan was plan SHA-256
`6781c302a573a01a9960837223f4a1aa66c99c1cd5fff21b5399a6df3a371f90`;
Critical/Important implementation findings remain blocking, while minor
findings are recorded for final triage.

## Execution preflight correction

The required pre-dispatch task/interface scan found two load-bearing allowlist
defects before Task 0 could freeze its map. They were corrected immediately;
the spec-status observation was adjudicated as non-normative because the
immutable design body/hash remains final and owner approval is recorded in the
plan, review, owner-decision addendum, and execution ledger.

| ID | Severity | Criteria | Finding | Disposition |
|---|---|---|---|---|
| P088 | Critical | P3/P12/P14 | Task 11 had to delete Task 8's temporary HTTP body bridge but could not edit its owning `internal/httpserver` files | Added the exact body/handler implementation and test files to Task 11's allowlist so bridge removal is reviewable and stageable in the owning task |
| P089 | Important | P5/P12/P14 | Task 18 required `fix-<owner-task>` staging IDs without defining them in Task 0's closed staging grammar | Defined remediation IDs as aliases of the existing owner-task allowlist, with changed-subset staging and strict rejection of every path outside that already-declared map |

The approved post-preflight implementation baseline is plan SHA-256
`f3030b0489446384979101ada6085106ecdb7100022000f50a7c6c1c206449ea`.

## Task 0 fix-round review

| ID | Severity | Finding | Disposition |
|---|---|---|---|
| P090 | Important | Task 4 generated names used positional digest extraction and review stages shared an overbroad map. | Freeze named fixture/record parsing, record-to-fixture binding, executable fixture matrix, and disjoint review/install maps. |
| P091 | Important | Staging recovery accepted incomplete normal maps and resolved dynamic state before empty-index no-op. | Require exact normal maps, changed-subset-only fix maps, cached-set validation, preserved bytes, and empty-index-first unstage. |
| P092 | Important | Task 1 lacked the stage-authority boundary, machine approval ledger, and fixed lock contract. | Freeze canonical stage/approval/evidence schemas and Git-dir lock before Task 1. |

## Spec amendment S109 — migration-12 NULL-safe checks

Owner-directed after Task 5. SQLite accepts a row whose `CHECK` evaluates to
NULL, so the §12 literal `subscription = account_route` admitted an OpenAI
usage row with `account_route='pro'` and a NULL subscription (`TRUE AND NULL`
is NULL; `NULL OR FALSE` is NULL). §12 now guards every nullable operand with
`IS NOT NULL`, states that request-log provider/route/subscription are all-null
or satisfy the matrix with non-null provider and route, and extends the
retained absent-identity rule so an absent-identity row has a null provider.
The amendment only closes the NULL hole: with a non-null subscription each
check evaluates exactly as before, legacy backfill rows are unaffected, and the
composite checks never evaluate to NULL, so preflight matches enforcement.

| ID | Severity | Criteria | Finding | Disposition |
|---|---|---|---|---|
| S109 | Important | R9/R12 | Unguarded composite checks admitted NULL-bearing rows that violate the provider/route/subscription matrix | Added `IS NOT NULL` guards and the all-null-or-valid request-log rule, matching committed `internal/store/migrate_v12.go` |
| S110 | Minor | R9/R14 | Spec text lacked the absent-identity ⇒ null-provider clause the DDL enforces | Added the clause to §12 |

An independent reviewer performed the required whole-document R1–R14 pass on
the amended specification and returned **zero unresolved actionable findings**
for the exact specification whose SHA-256 is:

```text
4e722c8b6af5e202bfd41f35e1ee1522b0e8c3731680fdea7c896ffa720dd79d
```

The plan's binding-design and Task 0 hash references were updated to this
digest; no plan step changed.

## Spec amendment S111 — historical hello-preflight endpoints

Owner-directed after inspecting the real v1 database. Before commit
`a4c2338` the audit log stored the raw request path; the owner's database
holds eight 401 hello-preflight rows with incoming endpoint
`/s/pro/anthropic/api/hello`, which the migration-12 closed list rejected, so
the preflight would have refused startup. Commit `b20e8df` added the three
`<base>/api/hello` values to the DDL; §12 now names the canonical list, the
historical values, why the copy digest forbids rewriting them, and that any
other pre-`a4c2338` raw path fails the preflight closed and must be removed from
a stopped, backed-up database before upgrading.

| ID | Severity | Criteria | Finding | Disposition |
|---|---|---|---|---|
| S111 | Important | R9/R12/R14 | The closed incoming-endpoint list rejected historical raw hello-preflight rows present in real v1 databases, blocking startup | Added the three historical values to the DDL and documented the list and pre-upgrade remedy in §12; runbook line deferred to Tasks 16/17 |

An independent reviewer performed the required whole-document R1–R14 pass and
returned **zero unresolved actionable findings** for the exact specification
whose SHA-256 is:

```text
e74b68529dbdd029881993b81c81184be79486a6feae7e42f170a1523b9dd314
```

## Spec amendment S112 — provider-normalized cache-hit ratio

Owner-directed after the Task 7 review. Anthropic `input_tokens` exclude cache
reads and writes, so the §12 formula `sum(cache_read)/sum(input)` printed
7,500 for an Anthropic turn with input 12 and cache read 90,000, while OpenAI
groups stay near 0–1 because Codex input already includes cached tokens. §12
now defines the ratio as the share of prompt tokens served from cache: OpenAI
keeps `sum(cache_read)/sum(input)`, printed unclamped because cached ≤ input
is not enforced; Anthropic uses
`sum(cache_read)/(sum(input)+sum(cache_read)+sum(cache_write))`, always in
0–1. Every denominator uses checked arithmetic. §15.2 requires cache-hit ratio
goldens for these cases.

| ID | Severity | Criteria | Finding | Disposition |
|---|---|---|---|---|
| S112 | Important | R1/R10/R14 | Anthropic cache-hit ratios were not comparable with OpenAI and could exceed 1 by orders of magnitude | Provider-specific denominators, explicit unclamped OpenAI bound, and required goldens |

An independent reviewer performed the required whole-document R1–R14 pass and
returned **zero unresolved actionable findings** for the exact specification
whose SHA-256 is:

```text
68a019565ec61e2c609b6a3db592105a8e1e2a781cb956c26972f08b424dde87
```

## Spec amendment S113 — Codex streaming summary bounds

Owner-directed via the post-Task-11 code review. The Codex backend accepts only
streaming Responses requests, and per-token delta events repeat the summary text
many times (a 4,158-byte summary arrives as about 280 KB of events), so the
§10.2 response limit, sized for a non-streaming body, capped real Codex
summaries near 3.6 KB. §10.2 now states that a Codex-source summary sets
`stream:true` with tools disabled; `max_summary_response_bytes` bounds the one
event buffer held at a time; visible text is appended into the counted content
builder with immediate overflow failure; processed stream bytes are bounded by
128 × `max_summary_response_bytes`; output items come from
`response.output_item.done` events and the terminal event supplies status and
usage. The content limit now counts any Markdown fence for both providers.
§15.2 adds SSE bound tests, and the plan's Task 11 Step 3 names `stream:true`
for Codex.

| ID | Severity | Criteria | Finding | Disposition |
|---|---|---|---|---|
| S113 | Important | R8/R13/R14 | The summary response limit was defined for a non-streaming body, so real Codex summaries failed near 3.6 KB | Per-event, content, and processed-stream bounds for the Codex SSE summary; memory formula unchanged |

An independent reviewer performed the required whole-document R1–R14 pass and
returned **zero unresolved actionable findings** for the exact specification
whose SHA-256 is:

```text
825942712dba9fad73c7606b51487ca78561e8472d004f74c6489c7eea3a3962
```

## Spec amendment S114 — background calls, summary identity, TTL sweep

Task 18's three independent reviews found five gaps the frozen text did not
cover; this amendment closes them.

- §6/§7 response denylist: `X-Request-ID` and `X-Codex-Proxy-*` are no longer
  copied from native upstream responses, so the local request ID and startup
  evidence cannot be overwritten.
- §10.1: a session request with no `role:"assistant"` message and no
  non-empty root `tools` is served statelessly. Claude Code's quota probe,
  `/model` check, and Haiku title call carry the session header; before this
  rule a title call on a Codex-bound session moved the binding to Anthropic,
  and the next Codex turn summarized the whole conversation (two wasted
  summary calls, up to 60 s each). Real turns, including the first turn after
  compaction, carry tools and keep the session.
- §10.2: the Anthropic-source summary `system` is a two-block array whose
  first block is exactly the Claude Code identity line, because the forwarded
  subscription OAuth credential is accepted only with it.
- §10.4: the 24-hour idle TTL is enforced for every unreferenced entry on any
  session acquisition, not only when the same session returns.
- §15.2 lists the three new behaviours. The plan's Task 18 Step 2 tagged
  race command skips `TestGatewayLiveAcceptance`, which by design fails (never
  skips) when unarmed.

An independent reviewer performed the required whole-document R1–R14 pass and
returned **zero unresolved actionable findings** for the exact specification
whose SHA-256 is:

```text
e204dd4104ec7f7a5698997f847c7d006ca5780147dba80c11a15ff0c7f658f2
```

## Spec amendment S115 — agent-keyed sessions, settings restore

Owner decisions after the Task 18 overnight report:

- §10.1: the session key adds the validated `X-Claude-Code-Agent-Id` (exactly
  one value, 8 to 64 lowercase hex; empty for the main thread). Each subagent
  gets its own binding, handoffs, bridge, and gate and never touches the
  parent's or a sibling's; an invalid, empty, or repeated value takes the
  stateless branch reported `disabled`. Agent entries share the store bounds.
  The old design-stop paragraph now cross-references this amendment; the
  value's per-subagent stability is confirmed live in Task 19.
- §15.3, §2 item 11, §3: the live harness may write global Claude settings
  only to put back a `/model` choice Claude Code itself persisted: a regular
  file whose only difference is its top-level `model` member (or a new file
  holding only it) is restored to its exact bytes and mode, then the preimage
  is re-verified. Any other difference, such as an edit from a concurrent
  Claude Code session, a removed file, invalid JSON, or any symlink, is left
  untouched and fails the run with `global_claude_settings_changed`.
- §15.2 lists the tests for both.

An independent reviewer performed the required whole-document R1–R14 pass and
returned **zero unresolved actionable findings** for the exact specification
whose SHA-256 is:

```text
0bdd06cf924ac587e4c868101d99e844b95ad251334e61dd4b30195782f3977c
```

## Spec amendment S116 — no Claude Code version pin

Owner decision (2026-11-03): Claude Code self-updates every day or two, so no
build may be pinned. Before this amendment the shared `internal/claudecli`
validator required `claude --version` to be exactly `2.1.282 (Claude Code)`
and `--help` to match a frozen fixture byte for byte, and the live evidence
required build `2.1.282`; with 2.1.316 installed, the Phase 0 probe and the
Task 19 harness both refused to start.

- §15.3 and the plan's Task 3 validator paragraph: any installed build is
  accepted whose `--version` is exactly `X.Y.Z (Claude Code)` and whose
  `--help` begins `Usage: claude ` and has its own entry for each option the
  closed launcher passes (`--setting-sources`, `--strict-mcp-config`,
  `--permission-mode` with `"manual"` among its own choices). A mention inside
  another option's description does not count: 2.1.316 names
  `--strict-mcp-config` again under `--restricted`. The live evidence records
  the observed build.
- The legacy-thinking compatibility record (captured on 2.1.282) expired at
  2026-10-31T23:59:59Z and applies to no build; nothing at runtime depends on
  the Claude Code version.

An independent reviewer performed the required whole-document R1–R14 pass and
returned **zero unresolved actionable findings** for the exact specification
whose SHA-256 is:

```text
369455948996674254bb3d50f496f5579e1a6877fd03b88338543af88fb2e4c7
```

## Spec amendment S118 — native inference identity encoding for metering

Live-validation fix for finding F-002 (2026-11-14), uncommitted on
`gateway/live-validation`:

- §7: transparent inference replaces the caller's `Accept-Encoding` with
  exactly `identity` whenever the caller admits identity under RFC 9110
  Section 12.5.3; a caller that excludes it (`identity;q=0`, or `*;q=0`
  without a positive `identity` entry), or whose field is outside the
  `coding[;q=qvalue]` grammar, keeps its own field. Count and model detail
  keep the caller's negotiation unchanged. Before this amendment Claude Code
  2.1.318's `gzip, deflate, br, zstd` was forwarded, Anthropic compressed the
  reply, the never-decoding usage observer reported `not_applicable`, and no
  native inference wrote a usage row (live request
  `01M7B3V1E0H2J1BHBNMHR5FTA8`).
- §12: the best-effort observer list records the identity request and the
  unchanged rule that an encoded reply is relayed unchanged, never decoded,
  and records no row.
- §15.2 lists the composed and unit tests.

No decoder, decoded buffer, or memory term is added; §11.1 is unchanged.

An independent reviewer performed the required whole-document R1–R14 pass on
2026-11-14 and returned **zero unresolved actionable findings** for the exact
specification whose SHA-256 is:

```text
50f77bef3ec0b6638c9993979458ad9e6446d02e67897b0296df248b9d9c7e36
```

The pass recorded two non-actionable nits, both optional and neither changing
behavior:

- N-1 (R13): §15.2's model-detail case is covered structurally by the shared
  native relay rather than by its own end-to-end assertion, and `*;q=0` and
  unparseable fields are tested at unit level rather than through the adapter.
- N-2 (R14): §7's "replaces every value with exactly `Accept-Encoding:
  identity`" also covers an absent header, where the field is added rather
  than replaced; the required outcome is the same.

The same review's one Low finding (L-1) concerned pre-existing case-variant
duplicate keys in the `auth import` parser, outside this amendment; it was
fixed in code and README as F-003 with no specification change. Amendment ID
S117 is unused.

## Spec amendment S119 — Claude Code system entries and truthful summary failures

Live-validation fix for findings F-201 and F-104 (2026-11-14), uncommitted on
`gateway/live-validation`. Every live provider switch failed open with
`handoff_failure:"provider"` and no handoff usage row: Claude Code 2.1.318
sends `role:"system"` entries inside `messages` (a Codex-to-Haiku turn carried
11 messages, 4 of them system), the source-summary projector rejected the
first one, and no summary request was ever sent in either direction.

- §10.2: system entries are summarized as user-role conversation data in both
  formats (never role `system`, which Anthropic accepts only directly before
  an assistant message or at the end of `messages`: live 400 "messages.23:
  role 'system' must precede an 'assistant' message or end the array"; never
  Codex `developer`); non-content members are dropped and a directive-only
  `content:[]` entry is omitted. Every summary request ends with one fixed
  user request turn after the conversation and any active prior handoff:
  live, Haiku given the instruction only in its system blocks answered the
  pending question ("4412", 4 output tokens) instead of summarizing. Every
  schema rejection, including text that is not JSON, is `invalid_output`.
- §13: new failure class `invalid_request` (summary request could not be
  built or exceeded its bound; no provider call); `provider` is kept for a
  source call that failed, including a summary body or stream cut short.
- §15.2 lists the composed and unit tests.

No bound, memory term, configuration key, or route changes. Live evidence on
the debug instance (fixed build, session `d04c1564-...`): Codex-to-Haiku
`01M7BCR1DZPVFN83YTCN37SF98` and Haiku-to-Codex `01M7BCRGWFZ8T7Z906GQDQR3R7`
both `handoff_outcome:"generated"`, with handoff rows
`01M7BCRBTFT5242W3X54Q49HCK` (openai/pro) and `01M7BCRQNBYZZMB6FVAS8HK90F`
(anthropic/active-oauth).

An independent reviewer performed the required whole-document R1–R14 pass on
2026-11-14 for the exact specification whose SHA-256 is:

```text
3f8dff9dfa24042cbd995e44e8e70ecdc5668ec889ac7ca89afeae2e1cd2c503
```

It did **not** return a clean result: one Major and four Minor actionable
findings remain unresolved, so S119 is not review-clean. The S119 code fixes
the live failure it targets (Claude Code `-p` sessions now hand off both
ways), and nothing below is a regression against the pre-S119 state, where
every Claude Code boundary already failed open.

| ID | Severity | Criteria | Finding | Required disposition |
|---|---|---|---|---|
| S119-A1 | Major | R1/R6/R14 | §10.2 projects system entries "with the same content" and also says "No tool definitions are sent". Interactive Claude Code system entries carry `tool_addition` blocks (finding F-304). Example: a recorded interactive body has message 4 = system `[text, tool_addition(Artifact), tool_addition(AskUserQuestion, cache_control)]`; on a switch from Claude to Codex the Anthropic-format summary request gets message 4 as role `user` with both `tool_addition` blocks copied verbatim, so a tool definition is sent, and Anthropic is expected to reject the block outside a system entry (not verified live). The Codex format already turns the block into text. | Spec and projector: render non-text system blocks in the Anthropic format as text data (as `tool_use`/`tool_result` already are) or omit them; add a test on a recorded interactive body |
| S119-A2 | Minor | R14 | "The fixed instruction stays the summary request's only instruction channel" contradicts the fixed closing user turn of the next sentence, which is also an instruction | Reword: the gateway's fixed texts (the instruction and the closing request turn) are the only instructions; system entries are data |
| S119-A3 | Minor | R14 | §10.3 "The coordinator never invents a synthetic user turn" now reads against the S119 summary request turn, and §10.3's list of what the summary-request bound includes omits that turn | Scope the sentence to the target request; name the request turn in the bound list (it fits the existing 16,384-byte fixed term of §11, so no bound changes) |
| S119-A4 | Minor | R10 | §13 defines `invalid_request` as a summary request that "could not be built from the incoming conversation or exceeded its bound", but the code also reports generator-input faults outside the conversation as `invalid_request` (two `Authorization` values, no Codex client for the subscription) | Widen the §13 wording, or report those as `provider` |
| S119-A5 | Minor | R8/R10 | §10.2 makes a Codex summary that exceeds a stream bound `invalid_output`. With the default 256 KiB event bound, the 128× processed-stream bound is 32 MiB, equal to the Codex transport's own raw-byte body limit, which counts SSE framing and so trips first; that error is now reported as `provider` (before S119 every stream error was `invalid_output`) | Map the transport's size-limit codes to `invalid_output`, or state the exception in §10.2 |

Status after amendment S121 (2026-11-14; confirmed by the independent
S121 review below): S119-A1 resolved (a system entry keeps only its text in
both formats, `tool_addition` and every other non-text block dropped; unit
test on a sanitized copy of the recorded interactive body, composed test
whose native stub rejects `tool_addition` outside a system entry); S119-A2
resolved (reworded: the fixed instruction and fixed request turn are the only
instructions, system-entry text is data); S119-A3 resolved (§10.3 sentence
scoped to the target request, request turn named in the bound list);
S119-A4 resolved by widening §13 to every case where the source provider is
never called; S119-A5 resolved in code (the Codex transport's size-limit
codes map to `invalid_output`) and stated in §10.2. Not taken up: review
round 2 R2-3 (a closed status sub-class for `provider`), which needs a new
§13 field.

Non-actionable note: the §10.2 description of where build 2.1.318 places
system entries is an observation, not a requirement.

## Spec amendment S120 — model detail resolves callable hidden aliases

Live-validation fix for finding F-101 (2026-11-14), uncommitted on
`gateway/live-validation`. `GET /anthropic/v1/models/<id>` answered a local
404 for every callable hidden Codex spelling (`...-sol-normal-extended`, which
Claude Code sends after stripping `[1m]`, `-long`, direct `[1m]`, and
`claude-gpt-*`), although Messages and token counting accepted the same IDs
(count_tokens for `...-extended`: 200, `input_tokens` 80). The registry built
detail only from advertised records while resolution also held the hidden
forms. This is pre-existing, not a gateway regression: v1's detail searched
only the listed models.

- §8: model detail answers exactly the IDs the registry routes to Codex. An
  advertised alias returns its own record; a hidden compatibility form returns
  the advertised record it routes to, whose `id` is that advertised alias. The
  list is unchanged, the hidden form reuses the advertised record's encoding
  (no new encoded bytes), a denylisted or collision-suppressed form has no
  local detail, and a pinned route answers 404 for an ID outside its view.
- §8 registry paragraph: detail shares the dispatch resolution.
- §15.2 lists the registry and surface tests.

No bound, memory term, configuration key, or route changes. Before it was
applied, the independent review corrected the proposed text in three places:
"an ID that Messages would reject" became an ID the registry does not route to
Codex (on the unpinned route Messages forwards an unknown ID to Anthropic
rather than rejecting it); the undefined "suffixless `-extended` wire ID"
became a generated large-context alias spelled without its `[1m]` client hint,
with the live IDs kept only as a marked example; and the pinned-route 404 and
the §15.2 test item were added.

| ID | Severity | Criteria | Finding | Disposition |
|---|---|---|---|---|
| S120 | Minor | R2/R4/R13 | Model detail returned a local 404 for callable hidden Codex IDs that Messages and token counting accepted | Detail answers exactly the routed Codex IDs with the advertised record; pinned 404 and tests stated |

The same independent reviewer performed the required whole-document R1–R14
pass for the exact specification whose SHA-256 is:

```text
302fda2c45ca5d07c7933c90eced464f002c97b72da8c91344730c62a8443ac9
```

The S120 text itself has **zero unresolved actionable findings** after the
corrections above. The whole document is **not** review-clean at this digest:
findings S119-A1 to S119-A5, recorded in the S119 section, remain unresolved.

## Spec amendment S121 — summary system entries keep only text; media placeholders

Follow-up to S119 for review round 2 finding R2-1 (Major) and S119-A1..A5,
plus finding F-401 (summary requests carried tool-result images as base64
text), uncommitted on `gateway/live-validation`.

- §10.2: a system entry is summarized as user-role data holding only its
  text; every non-text block, notably the `tool_addition` blocks interactive
  Claude Code sends after a mid-conversation tool change, is dropped, so no
  tool definition reaches a summary request (S119-A1). Example: recorded body
  message 4 = system `[text(107), tool_addition(Artifact),
  tool_addition(AskUserQuestion)]` was copied as a user message with both
  blocks into the Anthropic-source summary. An entry whose content precedes
  its role and already holds a non-text block fails the projection. Image and
  document blocks, top-level or inside a `tool_result`, become
  `[image omitted]` / `[document omitted]` in both formats: lane D measured a
  44 KB PNG raising the Codex-source summary from about 11K to 45,849 input
  tokens and the Claude-source one from 16-17K to 71.7K. The fixed
  instruction and the fixed request turn are the only instructions
  (S119-A2). The Codex transport's body/line/frame size limits stop a
  summary stream like the summary bounds (S119-A5).
- §10.3: "never invents a synthetic user turn" scoped to the target request;
  the request turn is named in the summary-request bound (S119-A3; fits the
  existing 16,384-byte fixed term, no bound change).
- §13: `invalid_request` covers every case where the source provider is
  never called (S119-A4); a size-limit stop is `invalid_output`.
- §15.2: S119 bullet extended with the tests.

No bound, memory term, configuration key, or route changes.

An independent reviewer performed the required whole-document R1–R14 pass on
2026-11-14 for the exact specification whose SHA-256 is:

```text
aed27eaafa38aa6d605c87a6c7a957b5a122c41755083693935e1afb97349c31
```

It confirmed S119-A1 to S119-A5 resolved as the S119 section states, against
code and tests. A projection of the recorded interactive body now emits
message 4 as one text block in both formats. It returned **no Blocker or Major
and two Minor actionable findings**, so S121 is not yet review-clean:

| ID | Severity | Criteria | Finding | Required disposition |
|---|---|---|---|---|
| S121-B1 | Minor | R14 | §10.2 says image and document blocks "at the top level of a message or inside a `tool_result`" become placeholders, "so no media bytes or media type reach a summary request". The code replaces exactly two positions: a message's own content blocks, and the direct elements of any block's `content` array. Media deeper than that, or under an object-valued `content`, still reaches the summary in both formats. Probed examples: a server-tool `web_fetch_tool_result` whose `content.content` is a base64 PDF `document`, and an image inside a `search_result` inside a `tool_result`; both were copied (escaped JSON in the Codex format, a verbatim block in the Anthropic format). Claude Code's own `Read`, `WebFetch`, and MCP results are direct `tool_result` elements and are covered | State the exact scope instead of the absolute "no media bytes" claim, or recurse through nested `content` |
| S121-B2 | Minor | R10 | §13 now says "a summary stream stopped by a size limit, including the Codex transport's own body, line, or frame limit, is `invalid_output`". The Codex transport's response-metadata limit (`response_metadata_too_large`, response headers or trailers over budget) is still `provider`, while the same overflow on an Anthropic-source summary is `invalid_output` | Name exactly the three limits in §13, or also map `response_metadata_too_large` to `invalid_output` |

Non-actionable notes: one line of the §10.2 S119/S121 paragraph exceeds the
spec's wrap width, and the build-2.1.318 placement description remains an
observation.

## Spec amendment S122 — structured-output Anthropic summaries; request turn names the user task

Live-validation fix for finding F-108 (lane A, :11001): two summaries whose
source model was `claude-haiku-5-5` were answered HTTP 200 (usage rows with 342
and 599 output tokens) and rejected by validation as `invalid_output`, while
Sonnet- and Opus-source summaries passed. The summary text is never logged and
the failure did not reproduce in eight further Haiku-source summaries of the
same conversation shape on the debug instance, so the exact deviation is not
known; assistant prefill is not available (current models, Haiku 5.5
included, answer it with 400).

- §10.2: for a source model in a documented structured-output family the
  Anthropic-source summary request carries the closed schema as
  `output_config.format` (`json_schema`, all fields required,
  `additionalProperties:false`, `version` enum `[1]`); other models keep the
  plain request; byte and count bounds stay with validation.
- §10.2: the fixed request turn names itself as the gateway's message and
  states that the objective is the user's task. Live, Haiku read the S119
  wording ("the latest request") as the request turn itself and wrote the
  objective "Provide a handoff summary of the conversation so far".
- §15.2: tests listed.

No bound, memory term, configuration key, or route changes. Live (debug
instance :11007, fixed build): Haiku-source switch `01M7BTBGEWFDW7G9PNMFH6E7GV`
`generated`, handoff row `01M7BTBQEBV32K54B6N2PRCGTF` (haiku, 200, out 1386),
objective = the user's task.

An independent reviewer performed the required whole-document R1–R14 pass on
2026-11-14 for the exact specification whose SHA-256 is:

```text
ec95ac0d39919319f9dda5ca94f85f23af3ac8287a624183afc6e231d6e7efcd
```

What the review checked:

- **Family list.** The nine families in §10.2 and in the code are exactly the
  models the Claude API documentation lists as supporting structured outputs:
  Fable 5 and 5.1, Mythos 5 and 5.1, Opus 5 and 5.5, Sonnet 5 and 5.5,
  Haiku 5.5, Opus 4.8, Haiku 4.5, and the legacy Opus 4.5 and 4.1.
- **Prefix matching.** Matching requires `-` after the family name, so
  `claude-opus-4-10` would not match `claude-opus-4-1`.
- **Schema features.** The format uses only supported features: object,
  array, string, integer, `enum`, `required`, and `additionalProperties:false`.
  It uses no `minLength` or `maxItems`.
- **Unlisted models.** Models outside the list, such as Opus 4.7/4.6 and
  Sonnet 4.6/4.5, keep the plain request.
- **Blast radius.** A summary 400 is still only a fail-open `provider`
  handoff failure. It never becomes a user-visible error.

It returned **no Blocker or Major and two Minor actionable findings**, so S122
is not yet review-clean:

| ID | Severity | Criteria | Finding | Required disposition |
|---|---|---|---|---|
| S122-C1 | Minor | R14 | §10.3 lists what the summary-request bound includes ("escaped bridge, prologue, epilogue, fixed summary instruction, fixed summary request turn, and JSON container growth") but not the fixed `output_config` format S122 adds, about 900 bytes. The fixed texts together stay under 3 KB, inside the 16,384-byte fixed term of §11, so no bound changes | Name the fixed structured-output format in the §10.3 list |
| S122-C2 | Minor | R13 | §15.2 says the request "for each documented structured-output family" carries the format. `TestSummaryAnthropicStructuredOutputFormat` covers six IDs (haiku-5-5, sonnet-5-5, opus-5-5, fable-5-1, opus-4-8, haiku-4-5). It does not cover the Mythos, Opus 4.5, or Opus 4.1 families, an exact family ID such as `claude-opus-5`, or a prefix-boundary negative | Add those cases to the table test, or narrow the §15.2 wording |

Non-actionable notes:

- **"Can only be one object of the closed shape" overstates.** A `refusal` or
  `max_tokens` stop can still return non-conforming text. The envelope and
  schema validation stay authoritative and report it as `invalid_output`.
- **The gateway claim is not verifiable.** The request turn's "comes from the
  gateway" claim is not authenticated, because conversation text can repeat
  it. The real turn is always last, and the bridge is injected as untrusted
  data (§10.3), so a forged copy can only shape the summary's content.
- **A request-side 400 remains possible.** Anthropic documents structured
  outputs as incompatible with citations. A supported-model summary over
  history containing a top-level citation-enabled block that the projector
  copies verbatim (for example a `search_result`) could still return 400 and
  fail open. Claude Code does not send such blocks.

S121-B1 and S121-B2, recorded in the S121 section, remain unresolved at this
digest.

## Spec amendment S123 — separate count capacity; session ID case like v1

Owner-approved live-validation fixes F-203 ("separate count capacity") and
F-103 ("lowercase like v1"), 2026-11-14.

- §11.1 (F-203): a Claude Code `/context` sends 40 to 86 count_tokens at once.
  Live (lane B, :11003), with 12 protected slots refused at once, 19 of 50
  Haiku counts and 3 of 36 Codex counts were a local 429. Counts of either
  provider now hold at most `settings.count_request_slots` (K, default 8,
  validated `K < protected_request_slots`) protected slots, so 4 stay free of
  counts for inference, which never waits. A count that finds its slots busy
  waits before its body is read, FIFO, among at most `max_inbound_connections -
  protected_request_slots - discovery_max_concurrency - 4` (110) waiters for
  at most 30 s, then gets the same 429 + `Retry-After: 1`; a client that
  leaves is 499 at once. Native counts use their own K-sized pool instead of
  `anthropic.max_concurrency`. K is a subset of the protected slots and
  waiters hold no body, so the retained envelope (509.9765625 MiB) is
  unchanged.
- §11 configuration: new key `settings.count_request_slots` (default 8,
  maximum 63, cross-field `< protected_request_slots`).
- §10.1 (F-103): an uppercase or mixed-case canonical UUID in
  `x-claude-code-session-id` is lowercased (ASCII A-F only) and that one value
  is used for the session key, the forwarded header, the Codex cache/session
  headers, and logs; every other noncanonical value is still 400 (owner
  decision: non-UUIDs keep the 400).
- §15.2: tests listed.

No route, error code, or memory term changes.

An independent reviewer performed the required whole-document R1–R14 pass on
2026-11-14 for the exact specification whose SHA-256 is:

```text
15baad81ec7e2d4b646797dea81316449072e5da1a90e6ac128de2a5263a8e1e
```

Confirmed against code and tests:

- Inference still never waits.
- Counts hold at most `K < P` protected slots. They take a count slot, then a
  protected slot, under one 30 s deadline.
- Waiting is FIFO: Go queues blocked senders, and a freed slot goes to the
  first waiter, never to a newcomer's non-blocking send.
- Waiters are capped at `W`. A cancel while waiting is 499, and no body is
  read while waiting.
- The native count pool is separate from native inference and from discovery.
  Any native count is also inside a protected slot, so native upstream
  concurrency stays at most `P + D`.
- The session header is lowercased (ASCII A–F only). The canonical check
  applies after lowercasing, and exactly one lowercase header spelling is
  forwarded.

It returned **no Blocker or Major and three Minor actionable findings**, so
S123 is not yet review-clean:

| ID | Severity | Criteria | Finding | Required disposition |
|---|---|---|---|---|
| S123-D1 | Minor | R2/R14 | §7 still says the Anthropic transport sets `MaxConnsPerHost=max_concurrency+discovery_max_concurrency`; the code now adds `count_request_slots` (8 + 2 + 8 = 18 at the defaults) | Restate §7 with the count pool |
| S123-D2 | Minor | R11/R14 | `count_request_slots` defaults to 8 and must be below `protected_request_slots`. A configuration that was valid before S123 with `protected_request_slots` between 4 and 8 (for example 8, to save memory) now fails startup with "cross-field: count_request_slots must be below protected_request_slots" until the operator adds the key. The spec and README state no upgrade note or derived default | Derive the default from P when the key is absent (for example `min(8, P-1)`), or document the upgrade step |
| S123-D3 | Minor | R7 | The 30 s count wait equals the server's whole-request read deadline (`ReadTimeout` 30 s, measured from the start of the request read, before headers). A count admitted after `header time + wait >= 30 s` reads a body larger than the first buffered bytes past that deadline and gets `400 invalid_request_error` from the body reader instead of being served or receiving the documented 429. Claude Code on localhost sends headers at once, so only counts admitted in the last milliseconds of the wait are exposed | End the count wait a margin before the read deadline (for example 25 s), or extend the read deadline once a count is admitted |

S121-B1/B2 and S122-C1/C2, recorded above, remain unresolved at this digest.

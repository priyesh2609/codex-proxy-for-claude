# Repository Onboarding Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox syntax for tracking. The user's one-commit authorization replaces intermediate commit steps.

**Goal:** Publish the existing gateway history plus one verified onboarding commit to the user-designated private repository, including task-oriented guides and portable Mac setup sources.

**Architecture:** Keep the gateway source at the repository root and preserve its canonical README contract. Store the existing installer/router together under `tools/macos-setup/`; assemble a source-only transfer package from a selected local Git commit plus explicitly allowlisted installer files. No current-machine service, settings, or credential operations occur during this work.

**Tech Stack:** Existing Go 1.25.14 gateway; Bash 3.2 installer; Python standard-library packaging/helper tests; existing TypeScript routing-plugin tests.

**Spec:** `plans/REPOSITORY-ONBOARDING-design.md`

## Global Constraints

- One new commit only, after verification; no intermediate commits, merge commits, or attribution lines.
- One-time publication authorization covers only `main` and its reachable history to `https://github.com/priyesh2609/codex-proxy-for-claude.git`; no other branches or tags.
- Keep historical/hash-bound documents at existing paths and unchanged.
- Preserve existing README configuration, route, and verification contracts; do not weaken tests to accommodate inaccurate documentation.
- Never run live acceptance, real account login/import, service installation/restart, or global settings modification on this machine.
- No credentials, runtime databases, logs, generated archives, installation state, or personal settings in the commit.
- Plans live under root `plans/`; documentation stays local in the repository, not hosted artifacts.
- Retain the previously reviewed installer safeguards and all 55 regression tests; retain the router's 29 tests and runtime behavior.

## Review Focus

1. A dirty checkout or untracked runtime file must not silently enter a transfer package; gateway source comes from an explicit commit and provenance identifies it.
2. Existing output directories, symlinks, and archive path traversal must fail without overwriting unrelated files.
3. A clone must be enough to assemble and run the packaged installer's checks; no original machine paths or sibling checkout dependencies.
4. New guides must keep service data separate from development data and distinguish restart from reinstall for launchd environment/path changes.
5. A publication scan must inspect the final commit and reachable history, not merely the current working files; synthetic test credentials are reviewed narrowly.

---

### Task 1: Integrate the source-only Mac setup package

**Files:**
- Create: `tools/macos-setup/setup.sh`
- Create: `tools/macos-setup/lib/install.sh`, `tools/macos-setup/lib/setup_helpers.py`
- Create: `tools/macos-setup/tests/test_helpers.py`, `test_shell.py`, `test_install_flow.py`
- Create: `tools/macos-setup/payload/agent-model-router/` containing the previously allowlisted 12 runtime/test/doc files only
- Create: `tools/macos-setup/payload/routing-policy.md`
- Create: `tools/macos-setup/RUNBOOK.md`, `TEST-RESULTS.md`, `README.md`
- Create: `scripts/package-macos-setup.py`
- Create: `tools/macos-setup/tests/test_repository_package.py`
- Modify: `.gitignore`, `Makefile`

**Interfaces:**
- Consumes: the reviewed standalone installer and router; gateway `git archive <commit>` output; existing installer `verify_manifest(package)` and `bash setup.sh --check`.
- Produces: `python3 scripts/package-macos-setup.py --output <absolute-new-output-directory> [--ref <local-commit-ish>]`, creating `codex-gateway-mac-setup/`, `codex-gateway-mac-setup.tar.gz`, and its `.sha256` file beneath that directory.
- Produces: `make package-macos-setup` with an ignored default output directory; a documented direct command with explicit output for repeatable fresh builds.
- Packaged `setup.sh`, `--configure`, `--rollback-settings`, and `gatewayctl` interfaces remain unchanged.

- [ ] **Step 1: Copy the reviewed installer/router sources and existing tests without changing behavior.** Do not copy its gateway payload, `dist/`, evidence, caches, original absolute-path provenance, or generated types. Compare copied runtime hashes with the reviewed standalone source. Keep the old standalone deliverable untouched.
- [ ] **Step 2: Add failing repository-package tests.** `test_package_contains_committed_gateway_and_allowlisted_setup` asserts the exported gateway `go.mod` equals `git show <resolved-ref>:go.mod`, the source hash/commit is recorded, all six router runtime files exist, and `payload/gateway/tools/macos-setup` does not exist. `test_package_omits_untracked_files` creates a harmless untracked sentinel and asserts it is absent. `test_existing_output_is_untouched` precreates a sentinel and asserts refusal with unchanged bytes. `test_package_rejects_symlink_input` substitutes an allowlisted input with a link in a disposable fixture and asserts refusal. `test_manifest_and_archive_match` compares every regular-file digest and refuses links/special entries. Use existing local commits, not new test commits.
- [ ] **Step 3: Run the new test file and observe failures caused by the missing packager.** Keep existing installer regressions unchanged.
- [ ] **Step 4: Implement the packager CLI with only the Python standard library.** Resolve the requested local ref to a commit hash; export committed gateway files, exclude the installer subtree/output and the previously omitted historical personal-auth-path review note, and record every exclusion. Use an explicit installer/router file allowlist and reject symlinks/special files. Never recurse through the working checkout or read runtime/credential directories. Generate fresh provenance, per-file manifest, normalized-owner tar archive, and SHA-256 sidecar. Refuse an existing output directory. Make no network or service calls.
- [ ] **Step 5: Add the Make packaging target and output/cache ignores.** Keep existing verification/operator targets' semantics unchanged. Document the Python prerequisite for packaging separately from the installer's compatible-Python provisioning.
- [ ] **Step 6: Run package tests plus all existing installer tests against the materialized final package.** Verify `bash -n` on installer scripts and a read-only `setup.sh --check`. Validate and run the router tests using the already installed local harness; record warnings separately from failures. No install, configure, login, or service commands.

### Task 2: Add task-oriented documentation and correct current guidance

**Files:**
- Create: `docs/README.md`, `docs/installation.md`, `docs/configuration.md`, `docs/usage.md`, `docs/agent-routing.md`, `docs/troubleshooting.md`, `docs/development.md`
- Modify: `README.md`, `docs/OPERATIONS.md`, `docs/DEFERRED.md`
- Create: `tools/macos-setup/tests/test_documentation.py`

**Interfaces:**
- Consumes: Task 1's packager command and unchanged packaged-installer commands; existing `scripts/proxyctl.sh`, Make targets, and canonical README tables.
- Produces: a root README start-here section linking the documentation index; a fresh-clone installation path and a distinct manual/adoption path; links that remain valid on GitHub and in a checkout.

- [ ] **Step 1: Add failing documentation checks.** Assert that the index links all seven new guides plus `OPERATIONS.md`, the README links the index, relative file links in the new guides resolve, and every guide has balanced code fences. Assert the installation guide names the real packager entry point and the distinction between fresh setup and adopting existing data.
- [ ] **Step 2: Run the checks and observe failure for missing guides.** Existing Go operator documentation contracts remain unchanged.
- [ ] **Step 3: Write the guides.** Installation: private clone, packaging, prerequisites, prompts, dedicated Pro/Enterprise logins, fresh keys, health/catalog gates, final offline settings confirmation, recovery, and manual service path. Configuration: YAML versus launchd settings precedence and restart/reinstall, no API-key/auth-token overrides, no copying refresh chains. Usage: service lifecycle, exact catalog aliases, native subscription `/login`, provider switching, per-model context warnings. Routing: policy arrays, specialist preservation, explicit user exceptions, fork/resume behavior, verification. Troubleshooting: symptom → local check → safe recovery, never print secrets. Development: hermetic versus approval-gated live tests, package rebuild/testing, publication checks and limitations. Link canonical README tables instead of duplicating them.
- [ ] **Step 4: Correct audited inconsistencies narrowly.** Separate `make run` development from service installation; replace operator-specific paths in current onboarding with clear absolute placeholders; scope Make isolation claims to verification rather than operator service commands; explain that `install` persists launchd overrides whereas restart uses the existing plist; place preimage verification after sealing; correct stale blanket claims about `[1m]` availability. Do not modify frozen historical evidence.
- [ ] **Step 5: Run documentation tests and the existing Go operator/runbook contracts.** Do not remove required safety phrases or relax assertions to hide contradictory instructions.

### Task 3: Verify, commit once, and publish only main

**Files:**
- All files from Tasks 1–2 and the approved design/plan.
- No runtime or global files.

**Interfaces:**
- Consumes: verified documentation/setup diff on `docs/repository-onboarding` based on `4287e8d`; user authorization for one commit and one push.
- Produces: one new commit, a fast-forwarded local `main`, and matching private remote `main`.

- [ ] **Step 1: Run the full hermetic project suite and verification gates.** `mise exec -- go test ./...`, formatting/vet and the relevant race/documentation checks; installer/package tests; router validation/tests; Bash syntax; package manifest/archive round-trip. Report every failed or skipped check. Avoid concurrent expensive test runs that cause known timing flakes.
- [ ] **Step 2: Obtain one focused independent review of the complete onboarding/packaging diff.** Verify and fix actionable findings with regression tests. Preserve prior review limits; do not create an open-ended review loop.
- [ ] **Step 3: Inspect the exact staged file list and diff, scan the final tracked tree and reachable history without printing matches, and classify any synthetic fixtures.** Recheck destination privacy and remote refs. Stop on a real/unresolved credential finding or a changed destination. No blanket test-directory secret exemptions.
- [ ] **Step 4: Create the one authorized commit.** Proposed message: `docs: add operator guides and portable Mac setup tooling`. Advance `main` by fast-forward only; no additional merge commit. Retain other branches/tags locally.
- [ ] **Step 5: Assemble once from the final committed source and verify the resulting provenance/manifest.** Reconfirm exact commit/tree and absence of unintended changes. Re-run relevant checks if anything changed after the verification in Step 1.
- [ ] **Step 6: Add/verify the named origin and perform the explicitly approved push.** Use an explicit `refs/heads/main:refs/heads/main` refspec with tag following disabled. Never use `--all`, `--mirror`, `--tags`, or force. Re-read the remote `main` SHA and privacy to confirm the result.
- [ ] **Step 7: Hand over repository and documentation links, the exact clone/setup commands, and validation limitations.** State that this Mac's running service/settings/credentials were untouched. Attach the committed docs/plan as local work products and close the work-state list only after confirmed publication.

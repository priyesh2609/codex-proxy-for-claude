# Validation scope

## Recorded standalone baseline — 2026-11-17

The original standalone package was validated against gateway commit
`4287e8d752cf8a873c7da05235b14d6f878154c6` and agent-model-router 0.1.0.
The results below describe that baseline, not automatic certification of every
future commit selected by the repository packager. The installer/router runtime
is retained unchanged in the repository integration. One historical review note
containing a source-machine auth-file path is omitted from portable exports,
not from repository history. Generated `SOURCE-PROVENANCE.json` records the
actual gateway commit, omissions, and installer hashes for each new package.

## Checks executed for that baseline

- Installer/helper Python suite: **55 tests passed**. Includes isolated real
  filesystem transactions, rollback after partial writes, refusal of newer user
  edits, settings/header/plugin preservation, duplicate JSON rejection, blocked
  paths, existing-root/port/service refusal and manifest tampering.
- Shell-flow tests use a temporary HOME, fake Codex/mise/launchctl commands, and
  a pseudo-terminal. Startup failure and health failure both stop before
  configuration; the successful simulated path orders key → health → configuration.
- Loopback HTTP test uses an ephemeral test server, verifies key header handling,
  bypasses environment proxy settings, and refuses redirects. It sends no model
  inference and does not use a real credential.
- Both exported Go commands built as Apple Silicon `arm64` executables using
  Go 1.25.14. Setup-facing packages passed: `internal/config`,
  `internal/credentials`, `internal/modelregistry`, `internal/settingsbackup`.
- The packaged routing plugin's **29 tests passed**. Plugin validation passed
  with no TypeScript diagnostics; optional marketplace author/icon metadata is
  omitted. The plugin is local and not submitted to a marketplace.
- Secret scans: clean for the new installer/router files, and clean for the
  unchanged gateway source scanned at its own root. A whole nested-package scan
  initially reported three pre-existing synthetic test literals because the
  gateway scanner pins their relative source paths; these are not real keys.
- Bash syntax checks passed. Packaging excludes binary build artifacts,
  runtime data, credentials, current global settings/instructions and logs.

## Independent review and verified corrections

A separate Astra reviewer found four bootstrap defects. Each was reproduced
with a failing regression before fixing it:

1. Pin the service label used by installation; the wrapper also ignores inherited
   runtime path/port/label overrides so it cannot target an unrelated job.
2. After successful automatic or manual rollback, verify the exact preimages,
   retire the active transaction pointer, and permit a new configure attempt.
   Historical backups are retained; conflicted rollback keeps its active pointer.
3. Treat Python older than 3.10 as missing, offer the approved Homebrew upgrade,
   and select a compatible executable even if PATH still points to the old one.
4. Reject colons in installation/plugin paths, since macOS plugin paths are
   colon-separated.

The reviewer also identified the historical path note omitted above. No real
credential contents were found. Tests and scoped secret scans were rerun after
these corrections. The original gateway source repository was not edited.

## Repository integration — 2026-11-17

- Full repository Python suite: **67 tests passed** — 55 retained installer
  tests, 9 repository-packaging regressions, and 3 documentation-navigation checks.
- Independent review found a new packager ancestor-symlink bypass: `tools/`
  pointing outside the checkout was accepted even when `tools/macos-setup/`
  itself was a real directory. Its regression failed first; parent-component
  validation now refuses it before creating output. Installer/runtime behavior
  itself was unchanged.
- `make fmt-check vet test` passed, including the full ordinary Go suite.
- Race checks passed for `internal/acceptance`, `internal/config`,
  `internal/credentials`, `internal/modelregistry`, and `internal/settingsbackup`.
- Router tests: **29 passed**; validation passed with optional author/icon
  warnings. Bash syntax and a generated package's read-only preflight passed.
- The full extended `make verify` gate (including 50-repeat race testing) was
  not run for this documentation/Python-packaging change. Gateway Go runtime,
  fixtures, and historical evidence were not changed.

These results cover the reviewed source change, not every future `--ref` or
future modification to allowlisted installer files. Check generated provenance
and rerun the relevant tests when assembling a different version.

## Laborious role (Haiku/Terra) — 2026-11-22

Adds a third routing role, `laborious`, with labels `haiku` and `terra`. It is
optional as a unit: the plugin still loads the earlier two-role policy, and
Haiku stays exempt there. With the role defined, Haiku requests are routed.

- Router tests: **42 passed** (29 before). New cases cover Haiku→Terra
  classification, role-agent and `[route:laborious]` selection, the laborious
  fallback and one-use labels, status output, a two-role policy still loading,
  partial laborious policies refused, and refusal of a saved exception that
  names a model the policy lacks. Existing tests that treated Haiku as out of
  scope now use `claude-fable-5-2` as the out-of-family model.
- Two guards were checked by disabling them: removing the saved-exception check
  failed its test, and removing the "Haiku only when laborious is defined" gate
  failed the two-role-policy tests. (The second run had both changes applied.)
- Installer suite: **71 passed** (67 before), including 4 new template tests that
  parse the shipped policy and run its GPT models through the real readiness
  gate. The gate now also requires `gpt-claude-pro-6-1-terra-normal`.
- A package built from this tree passed `--check`, its **55** packaged installer
  tests, its **42** router tests, and manifest verification. Plugin validation
  passed with only the earlier marketplace advice. The Go acceptance package
  (operator-doc contracts) passed; no Go source changed.
- The author's live global policy was parsed by the new plugin code: three
  roles, orders as the user set them.

Not covered: a real child launched on Terra or Haiku through the live gateway,
whether `gpt-claude-ent-6-1-terra-normal` exists in the live Enterprise catalog
(`make models` shows it), behavior of already-open sessions after the plugin
changed, and an independent reviewer, because routed subagents were unavailable
while the policy and plugin disagreed.

## Version command — 2026-12-08

`gatewayctl version` reports the package commit, a 12-digit package fingerprint,
the router plugin version and the Codex compatibility number from local files
only. The packager's `SOURCE-PROVENANCE.json` is now copied into the installed
`setup/` folder, and the router plugin manifest is `0.2.0`.

- Installer and repository suite: **80 passed** (71 before). New tests cover the
  report fields, a changed fingerprint, an installation without provenance
  (reports unknown, not an error), a missing plugin manifest, malformed
  provenance refused, an unrecognized root refused, the wrapper dispatching to
  this installation's `setup.sh` rather than the service script, `setup.sh`
  argument handling, and the installer copying provenance.
- A real built package, with a simulated installation root populated the way the
  installer populates it, printed the commit equal to `git rev-parse HEAD` and a
  fingerprint equal to an independent `shasum` of the provenance file.
- Not covered: a real installation that runs `gatewayctl version`, since the
  installer refuses on a machine that already has the gateway. Installations made
  before this change do not have the command.

## Not claimed

This is NOT a test of a fresh second laptop, Homebrew installation, a new
browser login, Enterprise inference, a reboot, or current availability of all
upstream models. Those steps must execute on the target Mac. The installer
performs metadata/health checks only; optional prompts in the runbook consume
real account usage only when the operator chooses them.

The package does not alter existing gateway runtime behavior. In particular,
launchd restarts unsuccessful exits, not intentional clean stops, and the
runtime still uses the catalog compatibility-version setting described in the
source README. No gateway on the source laptop was stopped or reconfigured.

## Reproduce local checks (no credentials needed)

```bash
/bin/bash -n setup.sh lib/install.sh
python3 -I -B -m unittest discover -s tests -v
claude plugin test payload/agent-model-router
claude plugin validate payload/agent-model-router
```

Use `bash setup.sh --check` for target prerequisites and package manifest
verification. It is read-only. Do not call the interactive install merely to
perform tests on a machine that already runs the gateway.

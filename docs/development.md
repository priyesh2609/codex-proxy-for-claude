# Development and release checks

[Documentation index](README.md) · [Mac setup sources](../tools/macos-setup/README.md)

## Build and run without touching the daily service

```bash
mise install
make build
make fmt-check vet test
```

The checked-in `.mise.toml` selects **Go 1.25.14**. `make build` writes a sibling
binary and renames it into place; it does not replace the installed service
binary. Never write directly over a running macOS executable: the existing
operator tooling uses atomic replacement because in-place writes can invalidate
its code signature and terminate it.

Foreground `make run` is for development, not installed-service management.
Use a new isolated data directory, explicit config, and a free port other than
the operator's daily **10001**. A no-account native gateway may be locally ready,
but authenticating a real Claude prompt still uses real provider credentials
and budget. Hermetic tests need no imported account or running daily proxy.

## Tests

| Check | Command | Scope |
|---|---|---|
| Full ordinary Go suite | `mise exec -- go test ./...` | Hermetic unit/integration tests; no live-acceptance tag |
| Fresh ordinary Go suite | `make test` | Same packages with cache bypass |
| Race suite | `make test-race` | Race detector |
| Format and vet | `make fmt-check vet` | Checks only; `make fmt` separately rewrites source |
| Installer, packager, navigation | `python3 -I -B -m unittest discover -s tools/macos-setup/tests -v` | Python 3.10+, temporary files/homes, fake external tools, ephemeral loopback HTTP |
| Shell syntax | `/bin/bash -n tools/macos-setup/setup.sh tools/macos-setup/lib/install.sh scripts/proxyctl.sh` | Bash syntax only |
| Router | `claude plugin test <disposable-router-copy>` | Local plugin harness, not live child inference |
| Router compatibility | `claude plugin validate <disposable-router-copy>` | Installed hooks API/types; missing optional author/icon metadata is not a type failure |
| Full extended Go gate | `make verify` | Includes repeated/race/leak/migration/fixture tests and secret scanning; substantially longer |

The [README verification table](../README.md#prerequisites-build-and-test)
describes the existing full gate and scanner prerequisites. Scanner failure on
a linked worktree or a directory containing local build/runtime artifacts is
not a clean result; use a clean source-only export for a separate scoped scan,
and explicitly report which gate was or was not run. Do not weaken scanner
rules to suppress unexplained findings.

The router validator can generate type files. Copy the router to a disposable
directory before running it so generated files do not invalidate a checksummed
installation package. No Node/npm dependency installation is needed by the
router sources.

## Package a transfer bundle

```bash
make package-macos-setup
```

This creates an ignored `dist/macos-setup/` output containing the runnable
package, archive, and checksum. It does not perform an installation, auth import,
service restart, or settings merge. Use a new output directory for each build:

```bash
python3 scripts/package-macos-setup.py --ref HEAD --output "$PWD/dist/release-next"
```

Inspect generated `SOURCE-PROVENANCE.json`: gateway source is exported from the
resolved local commit; installer/router inputs are allowlisted working-tree
files with individual hashes. Release from a reviewed clean checkout. An
uncommitted gateway fix will not be included merely because it exists on disk.
This explicit source-selection behavior is new to the repository packager; the
original standalone release used an already-prepared source snapshot.

The export excludes the nested installer source directory and one historical
host-auth-path review note; every excluded committed file is recorded with its
digest and reason. It does not rewrite the repository's history. The archive
contains regular files/directories, no symlinks, owner names, or Git metadata.
Manifests and SHA-256 detect corruption; they are not publisher signatures.

In the generated package, run `bash setup.sh --check` and the original installer
tests. Do not run its interactive installation just to test it on a machine with
an existing gateway. Refer to [recorded baseline validation](../tools/macos-setup/TEST-RESULTS.md)
for what the standalone package actually tested. A fresh-Mac login, reboot, and
Enterprise inference are not simulated by a passing hermetic suite.

## Live validation is separately gated

The [acceptance README](../internal/acceptance/README.md) documents consumed,
one-shot provider ledgers. Do not run live acceptance, Phase 0 capture, or a
`liveacceptance`-tagged test suite without new explicit owner approval and the
appropriate isolated setup. Never use the daily `:10001` instance for those
experiments. Publishing a private repository or importing two accounts does
not authorize Enterprise inference. Existing consumed ledgers are not reset.

## Private publication checklist

1. Confirm the exact destination, its private visibility, and the requested refs.
2. Review the staged file list and diff. Exclude credentials, runtime databases,
   logs, backups, generated binaries/bundles, and personal settings.
3. Scan the **current content and reachable Git history**, inspecting each
   credential-pattern match. Synthetic test fixtures require evidence; a test
   directory is not a blanket exception. Do not print matched values.
4. Review historical personal-path/account notes and author metadata separately
   from credential scanning. A private repo still distributes those records.
5. Run tests and record failures/skips, then obtain approval for the exact commit
   and remote operation. Use an explicit main-only refspec, no force, no automatic
   tag following, no `--all`, and no `--mirror` unless separately authorized.
6. Verify remote `main` matches the intended local commit and visibility remains
   private. Do not claim success from a local commit alone.

Concrete example: a note in commit **94** remains reachable after deleting it in
commit **101**. Pushing `main` uploads that history too; deleting only the current
file is not historical redaction. This is ordinary existing Git behavior, not a
packager change. A clean snapshot and a preserved-history publication are
separate owner decisions. Frozen evidence under `docs/upstream/` and historical
plans should not be casually rewritten to conceal provenance.

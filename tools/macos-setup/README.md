# Mac setup sources

These are the reviewed installer and local agent-routing plugin sources. Start
with [Installation](../../docs/installation.md) or the [full runbook](RUNBOOK.md).
Do not execute `setup.sh` here: this source directory intentionally has no
`payload/gateway/` or generated `manifest.json`.

## Build a runnable package

From the repository root, with Git, Make, and Python 3.9+:

```bash
make package-macos-setup
```

Output is `dist/macos-setup/`, ignored by Git. It contains the unpacked runnable
package, `.tar.gz`, and checksum. An existing output directory is refused;
choose a new one for another build:

```bash
make package-macos-setup MACOS_SETUP_OUTPUT="$PWD/dist/macos-setup-next"
```

The packager exports committed gateway source at local `HEAD`; it does not
include uncommitted gateway changes. It copies only the listed installer/router
working-tree files and records their SHA-256 digests. For example, editing
`internal/gateway/handler.go` without committing leaves that edit out of the
package, whereas editing this installer's `lib/install.sh` changes the recorded
installer hash. This source-selection boundary is new to repository packaging;
the original standalone release already had its gateway snapshot assembled.
For a release, use a reviewed clean checkout and verify `SOURCE-PROVENANCE.json`.

Only the original three installer test files are shipped in the runnable
package. Repository-packaging and documentation tests belong to the source
checkout, not the target installation. The gateway source is included once;
its nested `tools/macos-setup/` is excluded from the export. An unrelated
historical host-auth-path note is also excluded with its digest and reason.
Git history, runtime stores, keys, logs, binaries, caches, and personal settings
are never copied by walking the checkout.

## Local tests

From the repository root:

```bash
python3 -I -B -m unittest discover -s tools/macos-setup/tests -v
/bin/bash -n tools/macos-setup/setup.sh tools/macos-setup/lib/install.sh
```

Use Python 3.10+ for installer tests. For router validation/tests, copy
`payload/agent-model-router/` to a disposable directory first: the validator can
add generated type files. Do not modify a checksummed package and then reuse it
for installation. [Validation scope](TEST-RESULTS.md) distinguishes recorded
baseline results from fresh-target behavior that still needs operator testing.

Packaging and these local tests do not authenticate accounts, install services,
change global settings, or send inference requests. The interactive installer
performs those separately on the target Mac, with explicit prompts.

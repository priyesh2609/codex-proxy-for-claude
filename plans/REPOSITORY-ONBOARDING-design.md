# Repository onboarding and private publication

## Intent and approved scope

Make the private GitHub repository usable from a second Apple Silicon Mac: current installation, configuration, everyday usage, agent routing, troubleshooting, and operations guides, together with the already-tested portable installer sources.

The user chose guides plus installer integration, authorized one new commit after verification, and granted a one-time exception to push only `main` with its existing 100-commit history to `https://github.com/priyesh2609/codex-proxy-for-claude.git`. Other branches and archive tags stay local. This is not permission to change the repository's visibility, run live provider tests, or change this Mac's service/settings/credentials.

## Approaches

1. **Guides only:** least code change, but a clone still lacks the independently delivered setup package.
2. **Guides plus installer sources — selected:** a clone carries the setup tooling and routing plugin. Build the portable gateway payload from the repository instead of checking in a duplicate source tree.

The root README remains the canonical route/configuration reference because existing executable documentation contracts bind its tables. Add a concise onboarding/navigation section and link task-oriented guides to those tables rather than copying them. Historical plans and hash-bound upstream evidence keep their existing paths and contents.

## Design

- Add `docs/README.md`, `installation.md`, `configuration.md`, `usage.md`, `agent-routing.md`, `troubleshooting.md`, and `development.md`.
- Correct current guidance in `README.md`, `docs/OPERATIONS.md`, and `docs/DEFERRED.md` where it conflicts with the actual installed-service behavior.
- Store the tested Bash/Python setup implementation, regression tests, portable router sources, and policy together in the repository. Add only the minimum packaging/entry-point adaptation needed to use one gateway source tree.
- Generate transfer bundles locally in an ignored build directory; do not commit archives, generated manifests, installed binaries, credentials, logs, settings, backups, or databases.
- Preserve fresh-install-only behavior, dedicated Pro/Enterprise logins, fresh client keys, health/catalog checks before settings changes, explicit offline confirmation, preimage backups, and conflict-aware rollback.
- Keep all gateway runtime code and current machine configuration unchanged.

## Concrete boundaries

**Service versus development:** an installed service uses `~/.codex-proxy/data` by default; `make run` uses a checkout-relative store unless configured otherwise. Running one after the other does not move the first store's two imported subscriptions or its client key. The operator can otherwise see authentication failure despite an earlier successful import. Existing behavior already does this; the new guides separate the two modes and require explicit adoption of existing data.

**Source packaging:** a clone has one gateway source tree. Packaging creates a second, disposable export only under an ignored output directory; the final transfer bundle contains that source, the installer, and router. The old standalone package already had its source payload prepared in advance. Repository integration must reproduce that payload without copying unrelated files from the working machine.

**Publication:** pushing `main` uploads all 100 reachable commits plus the approved onboarding commit. Removing a personal-path note in commit 101 would leave it reachable in commit 94. The user explicitly chose to preserve the existing private history; this task does not rewrite it. Credential-shaped test literals must be distinguished from actual credentials, and any unresolved credential finding blocks publication.

## Verification and non-goals

Run the full hermetic Go suite, installer/helper tests, router tests and validation where supported, Bash syntax checks, documentation/link checks, and generated-bundle manifest/provenance checks. Scan the publication tree and reachable history without printing credential-like matches.

No claim of a real fresh-Mac installation, browser login, reboot test, or Enterprise inference is made. Those remain owner-run. No new credential/storage/routing behavior, automatic updates, public hosting, workflow deployment, or remote publication of other refs is included.

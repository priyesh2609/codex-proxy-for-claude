# Operations runbook

This runbook covers the local-only gateway data set, upgrade, rollback, and the
manual Claude Code configuration change. Commands use `<...>` placeholders and
must be run only against the exact reviewed paths. Never place a real client
key, OAuth token, credential-encryption key, or signature key on a command line
or in shell history.

[Documentation index](README.md) · [Installation](installation.md) · [Daily usage](usage.md)

Hermetic verification targets and isolated live-test tooling do not manage the
normal `:10001` service or rewrite global settings. **Operator service targets
below do stop/start and manage that service when explicitly invoked.** The
daemon and `proxyctl.sh` do not edit global Claude/Codex settings. The separate
[fresh Mac installer](installation.md) can merge Claude settings with explicit
offline confirmation and backups; it is not run by tests or packaging targets.

## State inventory

With the foreground development default `DATA_DIR=./data`, the runtime state is
below. An installed service instead defaults to `~/.codex-proxy/data`; use its
resolved data path rather than assuming the two stores are the same:

| Exact path | Required mode | In a data backup? |
|---|---:|---|
| `./data/` | `0700` | Yes, as the archive root `data/`. |
| `./data/codex-proxy.db` | `0600` | Yes |
| `./data/codex-proxy.db-wal` | `0600`, when present | Yes |
| `./data/codex-proxy.db-shm` | `0600`, when present | Yes |
| `./data/credentials.key` | `0600` | Yes; it must match the encrypted DB rows. |
| `./data/signature.key` | `0600` | Yes; required by the fail-closed gateway loader. |
| `./data/oauth-refresh-<subscription>.lock` | `0600` | Yes (empty coordination files). |
| `./data/diagnostics/errors.jsonl` (+ `.1`) | `0600` | Yes; sanitized errors only, 7-day retention. |
| `./data.codex-proxy.lock` | `0600` | **No.** The data-directory lock sidecar lives beside the directory and is never archived. |

For a custom location, replace `./data` with the exact absolute `DATA_DIR`; the
sidecar is `<canonical parent>/<DATA_DIR name>.codex-proxy.lock`. If the service
user cannot create files in that parent, pre-create the sidecar once as an
empty regular `0600` file owned by the service user; an unsafe sidecar fails
with `data_dir_lock_unavailable`.

These are separate rollback domains and are never inserted into a data backup:
`config.yaml`, Claude Code settings, the repository-embedded compatibility
artifacts, and the operator-selected Pro/Enterprise source auth files (never
changed or removed by this runbook). Keep the original external login homes
separate from the proxy's encrypted data directory.

## Safe shutdown

For a foreground process, press `Ctrl-C`. For a supervised process, send
`SIGTERM` to the exact PID recorded by that supervisor. Do not use a broad
`pkill` pattern. The server stops accepting work, cancels lifecycle probes,
drains the transition coordinator, has a 10-second graceful HTTP shutdown
window, and releases the data-directory lock last.

For a lock-aware (schema-12) binary, the lock sidecar is the liveness oracle:
`codex-proxy data backup` and `data restore` fail with `data_dir_busy` (exit 4)
while any server or maintenance command holds it.

### Stop proof for the first upgrade from a non-locking binary

Binaries before the data-directory lock (schema 1–11) do not take the sidecar,
so the sidecar cannot prove they are stopped. For the first upgrade only:

1. Terminate the exact foreground or supervisor PID and wait for it to exit:

   ```bash
   kill -TERM '<exact-server-pid>'
   while kill -0 '<exact-server-pid>' 2>/dev/null; do sleep 1; done
   ```

2. Prove the configured listener is closed. No output (exit status 1) is the
   stopped state:

   ```bash
   /usr/sbin/lsof -nP -iTCP:'<configured-port>' -sTCP:LISTEN
   ```

3. Run the new binary's `data backup` (below). Before its first source read it
   runs `/usr/sbin/lsof -F0 --` over the verified database, WAL, and SHM paths,
   and refuses with `data_dir_busy` (exit 4) if any process still holds one
   open. A missing or failing `lsof`, unexpected output, or stderr is
   `preflight_unavailable` (exit 6); there is no best-effort fallback. `lsof`
   exits 1 while still printing records when only some of the named files are
   open; that is also `preflight_unavailable`. Find and stop the holder, then
   rerun.

After the first schema-12 open, only lock-aware binaries may use the directory.

## Run at login and day-to-day operation (macOS)

`scripts/proxyctl.sh` runs the gateway as a per-user launchd LaunchAgent that
starts at every login and is restarted after a crash. Every command is a Make
target; `make help` lists them. The tooling never edits Claude Code settings,
`~/.codex`, or any credential file.

```bash
make service-install      # build, install the binary, register the login service, start it
make doctor               # check the whole setup, including the Claude Code settings
make status               # service state, port, health, Codex login state
```

| What | Default (override with `make ... PORT=<n> DATA_DIR=<absolute-path> CONFIG_PATH=<absolute-path>`) |
|---|---|
| Installed binary | `~/.codex-proxy/bin/codex-proxy`; the previous build stays as `codex-proxy.prev` |
| Data directory | `~/.codex-proxy/data` |
| Config | `~/.codex-proxy/config.yaml`, seeded once from the repository's `config.yaml`; edit it there, then `make restart` |
| Logs | `~/Library/Logs/codex-proxy/gateway.out.log` and `gateway.err.log`, rotated at 10 MiB whenever the service starts |
| Backups | `~/.codex-proxy/backups/` |
| Login agent | `~/Library/LaunchAgents/local.codex-proxy.gateway.plist` |

Only `make service-install` saves the selected path/port/label values in
`~/.codex-proxy/proxyctl.env` and writes the launchd plist. Later commands use
those saved settings without flags. Ordinary `start`/`restart` does not persist
new overrides or rewrite the existing plist. Editing YAML at the existing
config path requires restart; changing the launchd port or paths requires an
explicit, reviewed service installation with the new values.

For example, if the plist specifies port **10001**, `make restart PORT=10002`
still launches on **10001** but its health check targets **10002**. This is
pre-existing behavior, not a new reconfiguration feature; use the installation
operation and update the client URL deliberately. A bare `PORT` or `DATA_DIR`
in your shell is ignored by this operator utility: only Make command-line
forwarding and `CODEX_PROXY_*` variables override its saved settings.

The fresh Mac installer selects logs under `<install-root>/logs/` rather than
the manual service default above. Its installed `gatewayctl` pins that root
and label; use it when operating a custom-root installation. See
[Configuration](configuration.md) for the separate installer metadata and
launchd environment limitations.

**Adopting an existing data directory.** Name it and its config explicitly:

```bash
make service-install DATA_DIR='<absolute-data-dir>' CONFIG_PATH='<absolute-config.yaml>'
```

Before the installed binary touches an existing database, the installer takes a
verified `data backup` into `~/.codex-proxy/backups/pre-install-<time>` and
stops if any process still holds the files open. Only one process can hold the
port and the data-directory lock, so a proxy you started in a terminal must be
stopped (`Ctrl-C`) first; the installer names any process that holds the port.

| Event | What happens |
|---|---|
| Login | launchd starts the service. |
| Crash, for example `kill -9` | launchd restarts it after its 10 s throttle (measured: back after 7 s). |
| Clean exit, for example a plain `SIGTERM` | Treated as intentional and left stopped until `make start`. |
| `make stop` | Graceful stop (up to 30 s); it returns at the next login unless you also run `make service-disable`. |
| `make restart` | Graceful stop, then start; use it after editing the config. |

**Why the service runs an installed copy and never `bin/codex-proxy`.** macOS
kills a running binary whose file changes underneath it. On 2026-11-14 an
in-place `cp` over a running gateway killed it three times in 90 seconds
(06:10:06, 06:10:48, 06:11:29), each `SIGKILL (Code Signature Invalid)`. The
installer therefore copies the binary beside its final name and renames it into
place; a running copy keeps its own file. `make build` does the same. Do not
`cp`, `go build -o`, or redirect output over a binary that is running.

| Command | What it does |
|---|---|
| `make upgrade` | Builds the current source. If it differs from the installed binary: stops the service, takes `pre-upgrade-<time>`, swaps the binary, starts, waits for health. If the new binary does not come up and a migration already ran, never start an older binary on that directory: `make restore` the pre-upgrade backup first. |
| `make backup` | Stops the service for a moment, writes `manual-<time>`, starts it again. |
| `make restore BACKUP=<dir> CONFIRM=1` | Moves the current data aside as `data.replaced-<time>` (never deletes it), restores the backup, starts the service. |
| `make reauth SUBSCRIPTION=pro AUTH_FILE=<file>` | Stops the service, imports the login, starts it. Use a login created only for the proxy (for example `CODEX_HOME=~/.codex-proxy-pro codex login`): two programs refreshing one token chain invalidate each other. |
| `make models` | Lists the Codex model IDs the running gateway serves. Reads the client key from `CODEX_PROXY_CLIENT_KEY` or asks for it with hidden input; the key is sent on stdin, never in a process argument. |
| `make keys-issue KEY_USER=<name> KEY_DEVICE=<name>`, `make keys-list`, `make keys-revoke KEY_ID=<id>` | Client key management. |
| `make usage`, `make auth-status`, `make cli ARGS='<subcommand>'` | The matching `codex-proxy` subcommands with the service's data directory and config. |
| `make claude-config` | Prints the three entries Claude Code needs; the permanent edit is the manual procedure below. |
| `make service-uninstall` | Unloads and removes the agent. Data, config, binary, logs, and backups stay. |

`make doctor` also reports an `ANTHROPIC_API_KEY` or `ANTHROPIC_AUTH_TOKEN` that
a shell startup file exports (remove it: it bypasses your Claude login), a
Claude Code base URL that does not point at this gateway's port, and a Codex
alias saved as Claude Code's default model, which a Claude Code started without
the gateway cannot reach. It also warns when `CLAUDE_CODE_MAX_CONTEXT_TOKENS` is
set neither in the Claude Code settings `env` block nor in the shell. In the tested builds, unknown
custom aliases can make Claude assume a 1m window instead of the catalog's actual
window (for example 272K for Astra standard or 500K for 6.1 Sol standard).
The warning does not fail the check and is not an instruction to apply one
global limit to every model. See [Usage](usage.md#models-and-context-windows).

## Data backup and restore

Both commands take the exclusive data-directory lock and therefore refuse while
a server or another maintenance command runs. Paths must be canonical absolute
paths with no symlink components; there are no positional forms or inferred
directories.

```bash
./bin/codex-proxy data backup --data-dir '<absolute-data-dir>' --output '<absolute-new-backup-dir>'
./bin/codex-proxy data restore --backup '<absolute-backup-dir>' --data-dir '<absolute-empty-target-dir>'
```

**Backup** requires a stopped directory. `--output` must not exist, must be
outside `DATA_DIR`, and its parent must already exist; the backup is staged in
a `0700` sibling in that parent and published by one rename followed by a
parent fsync. The rename is not a no-replace rename: the command re-checks that
`--output` is still absent just before it, so do not create that path yourself
while a backup runs. It copies every directory (including empty ones) and every
regular file—the database, WAL, SHM, both keys, lock files, logs, and
diagnostics—with exact bytes and permission bits. Symlinks and other file kinds
fail closed. Backup never opens the source or the published copy with SQLite:
it inventories the source before and after the copy and the copy itself, and
publishes only when all three are identical; any change is `data_dir_busy`. It
reads the schema version from a disposable clone that is deleted afterward.

The published backup directory contains exactly `manifest.json` (`0600`) and
`data/` (the source root mode). The manifest is canonical JSON with schema
`codex-proxy-data-backup-v1`, the source schema version, every entry's path,
kind, mode, size, and SHA-256, and a whole-tree digest. Limits: 100,000
entries, 32 MiB manifest, 16 GiB per file, 64 GiB total.

**Restore** verifies every manifest entry and the tree digest before touching
the destination. The destination's parent must exist and the destination must
be absent or an empty directory; a live,
nonempty, or locked destination is refused. It rebuilds the tree in a staging
sibling, re-enumerates every staged directory against the manifest, preserves
modes, and installs it with one atomic rename while holding the destination's
lock. Extra, missing, corrupt, partial, symlinked, or unknown-version entries
fail before any destination mutation.

| Exit | Output | Meaning |
|---:|---|---|
| 0 | stdout `backup_complete` or `restore_complete` | Published or restored. |
| 2 | stderr `invalid_grammar` | Wrong subcommand, flag, order, or argument count (only the exact five-argument forms above; no `--flag=value`). |
| 3 | stderr `unsafe_path_or_manifest` | Non-canonical, symlinked, overlapping, or existing output; a missing parent; an unsafe lock sidecar (the backup/restore form of `data_dir_lock_unavailable`); a bad or tampered manifest; a name collision on the target filesystem. |
| 4 | stderr `data_dir_busy` | Lock contention, a legacy open handle, or the source changed during backup. |
| 5 | stderr `io_or_fsync_failure` | A copy, write, rename, or fsync failed, or the command was interrupted (`Ctrl-C`/`SIGTERM`). Usually nothing was published, but see the note below. |
| 6 | stderr `preflight_unavailable` | Liveness could not be proven: `lsof` missing or failing, unexpected output or stderr. |

**After exit 5, inspect the target.** When the final rename succeeded but the
parent-directory fsync failed, the new backup directory (or restored
`DATA_DIR`) is visible but its durability is unproven, and the exit is still
5. If `--output` now exists, verify it by restoring it into a scratch
directory as shown below, or move it aside and run the backup again; after a
restore, move the target aside and restore again.

**Crash leftovers.** Staging and clone directories are removed on every
handled failure, but a crash or `kill -9` can leave one beside the output or
target, named `.<name>.backup-stage-<random>`, `.<name>.backup-clone-<random>`,
or `.<name>.restore-stage-<random>`. Each is `0700` and may contain the
database and `credentials.key`. With no maintenance command running, list and
remove only those exact names:

```bash
ls -la '<absolute-parent-of-output-or-target>'
rm -rf -- '<absolute-parent-of-output-or-target>/.<name>.backup-stage-<random>'
```

Messages never contain paths or file contents. Store backups on encrypted
storage with operator-only access. Verify a backup by restoring it into a new
empty directory and listing it:

```bash
./bin/codex-proxy data restore --backup '<absolute-backup-dir>' --data-dir '<absolute-scratch-restore-dir>'
ls -laR '<absolute-scratch-restore-dir>'
```

The restored listing must show `codex-proxy.db`, `credentials.key`, and
`signature.key` at `0600` beneath a `0700` directory, plus any WAL/SHM and
diagnostics that existed. Remove the scratch copy after inspection.

## Upgrade to schema 12

Schema 12 is forward-only from the instant its migration commits, regardless of
row contents. Every new-binary command that opens the database—`serve`, `auth`,
`keys`, or `usage`—applies it. Therefore:

1. Stop every prior-version process using the
   [first-upgrade stop proof](#stop-proof-for-the-first-upgrade-from-a-non-locking-binary).
2. Take and verify a `data backup` of the stopped directory. Keep this
   pre-upgrade backup; it is the only rollback point.
3. Start the new binary (`make run`). The migration runs a read-only preflight
   first. On success it upgrades atomically; on failure nothing changes.
4. Never start a prior binary against the upgraded directory.

### Migration-12 preflight rejection

If startup reports
`migration 12 preflight rejected legacy rows: <table> <code>=<count>`, the
database is unchanged and the listed legacy rows violate schema 12. Before
commit `a4c2338` the request log stored raw request paths. The three historical
Claude Code hello-preflight paths (`/anthropic/api/hello` and its `/s/pro` and
`/s/enterprise` forms) are accepted, but any other raw path fails as
`request_log incoming_endpoint=<n>`. Request-log rows are sanitized
operational history with 30-day retention, so the reviewed fix is to remove
exactly the offending rows. This is a **manual step on a stopped, backed-up
directory**:

1. Confirm the server is stopped and the pre-upgrade `data backup` from step 2
   above exists and restores.
2. Remove only the request-log rows whose endpoint is outside the schema-12 set:

   ```bash
   sqlite3 '<absolute-data-dir>/codex-proxy.db' "DELETE FROM request_log WHERE incoming_endpoint NOT IN (
     '/anthropic/v1/messages','/anthropic/v1/messages/count_tokens','/anthropic/v1/models','/anthropic/v1/models/{model}','/anthropic/unknown',
     '/s/pro/anthropic/v1/messages','/s/pro/anthropic/v1/messages/count_tokens','/s/pro/anthropic/v1/models','/s/pro/anthropic/v1/models/{model}','/s/pro/anthropic/unknown',
     '/s/enterprise/anthropic/v1/messages','/s/enterprise/anthropic/v1/messages/count_tokens','/s/enterprise/anthropic/v1/models','/s/enterprise/anthropic/v1/models/{model}','/s/enterprise/anthropic/unknown',
     '/anthropic/api/hello','/s/pro/anthropic/api/hello','/s/enterprise/anthropic/api/hello');"
   ```

3. Confirm `codex-proxy.db`, `-wal`, and `-shm` are still `0600`, then start
   the new binary again.

For any other table or code (for example a `usage_records` failure), do not
delete rows: stop, keep the backup, and escalate with only the preflight line.

## Rollback

**Binary/data rollback.** Stop all proxy processes (the lock proves lock-aware
ones are gone). Move the upgraded directory aside to a named quarantine path,
restore the matching pre-upgrade backup into the now-absent `DATA_DIR`, and
only then start the older binary:

```bash
mv '<absolute-data-dir>' '<absolute-quarantine-path>'
./bin/codex-proxy data restore --backup '<absolute-pre-upgrade-backup-dir>' --data-dir '<absolute-data-dir>'
```

Run the restore with the new binary (the older one has no `data` command). A
prior binary must never open the schema-12 directory. After the restore, run no
other new-binary command (`auth`, `keys`, `usage`) against that `DATA_DIR`:
they open the store without the data-directory lock and would apply
migration 12 again, after which the older binary's metering inserts fail
(the new `provider` and `request_kind` columns are `NOT NULL`). Rolling back to an
older binary after `2026-10-31T23:59:59Z` does not reactivate the legacy
thinking heuristic.

**Configuration rollback** restores the exact prior Claude Code settings from
the protected preimage (below). Neither rollback path deletes or modifies
Claude credentials or Codex source auth files.

## Manual Claude Code settings migration and rollback (Darwin only)

This is a one-time, **manual**, **offline** maintenance procedure. The proxy
never edits Claude settings itself, and no test or Make target runs it. The
helper records the exact prior settings file (bytes, owner, mode, digest)
without printing any value, and later restores exactly that state.

The helper is Darwin-only in v1; on other platforms it returns
`preflight_unavailable`. Build it first:

```bash
mise exec -- go build -trimpath -o bin/claude-settings-preimage ./cmd/claude-settings-preimage
```

**Offline precondition.** Before `capture`, `seal-current`, or `restore`:
exit every Claude Code session and wait for each exact terminal or supervisor
PID to terminate, close the Claude login UI and every editor that can write the
settings file, and keep them stopped until the helper returns. `--offline` is
your acknowledgement of this, not a lock. The helper additionally refuses with
`settings_writer_active` if a Claude process or an open handle on the settings
file or its directory is visible, and with `preflight_unavailable` if it
cannot prove that. Process detection recognizes only native `claude` and
`Claude.app` executables; an npm-installed Claude Code runs as `node` and may
not be detected by name (only an open handle on the file would show). Your
manual stop of every Claude Code process is the real guarantee. A writer started after its final check violates this
contract. This one-time stop does not affect later provider switching.

Use the canonical absolute path of the settings file you actually use (usually
`~/.claude/settings.json`, written out in full) and a new backup directory
outside the repository and outside any data backup:

1. **Capture** the prior state (works whether or not the file exists):

   ```bash
   scripts/claude-settings-preimage.sh capture --settings '<absolute-claude-settings-file>' --backup '<absolute-new-settings-backup-dir>' --offline
   ```

   Do not run `verify` yet: capture is unsealed, and verification returns
   `backup_not_sealed` until step 4 seals the edited state. The helper has
   always enforced this order; this corrects the earlier runbook example.

   To discard a capture before any edit:

   ```bash
   scripts/claude-settings-preimage.sh abandon-capture --backup '<absolute-new-settings-backup-dir>'
   ```

2. **Command-scoped validation first.** With the new proxy running normally,
   validate the configuration without editing any file, in one shell only:

   ```zsh
   read -r -s 'CODEX_PROXY_CLIENT_KEY?codex-proxy client key: '
   echo
   env -u ANTHROPIC_API_KEY -u ANTHROPIC_AUTH_TOKEN \
     ANTHROPIC_BASE_URL='http://127.0.0.1:10001/anthropic' \
     ANTHROPIC_CUSTOM_HEADERS="X-Codex-Proxy-Key: $CODEX_PROXY_CLIENT_KEY" \
     CLAUDE_CODE_ENABLE_GATEWAY_MODEL_DISCOVERY=1 \
     claude
   ```

   Inside that session: send one prompt on a native Claude model, then
   `/model <exact-pro-generated-alias>` and one prompt, then `/model` back to
   the native model and one prompt. Use only a Pro-generated alias; never `gpt`,
   `gpt-ent`, or an Enterprise alias. Exit Claude Code and
   `unset CODEX_PROXY_CLIENT_KEY`.

3. **Manual permanent edit.** With Claude Code still stopped, open the settings
   file in an editor and set, in its `env` object, exactly
   `ANTHROPIC_BASE_URL` = `http://127.0.0.1:10001/anthropic`,
   `ANTHROPIC_CUSTOM_HEADERS` = `X-Codex-Proxy-Key: <your cdx_ key>`, and
   `CLAUDE_CODE_ENABLE_GATEWAY_MODEL_DISCOVERY` = `1`. Remove any
   `ANTHROPIC_API_KEY` and `ANTHROPIC_AUTH_TOKEN` entries, and any
   `ANTHROPIC_MODEL`/`ANTHROPIC_DEFAULT_MODEL` override. Also make sure neither
   variable is exported by your shell profile. Keep the file `0600`; it now
   holds the client key. Close the editor.

4. **Seal** the edited state immediately, then verify:

   ```bash
   scripts/claude-settings-preimage.sh seal-current --settings '<absolute-claude-settings-file>' --backup '<absolute-settings-backup-dir>' --offline
   scripts/claude-settings-preimage.sh verify --backup '<absolute-settings-backup-dir>'
   ```

5. Start Claude Code normally. Switch Claude accounts only through Claude
   Code's own login interface; select Codex models with `/model <alias>`.

**Rollback** (with the same offline precondition) reinstates the exact prior
bytes, owner, and mode—or the prior absence—only if the file still matches the
sealed state:

```bash
scripts/claude-settings-preimage.sh restore --backup '<absolute-settings-backup-dir>' --settings '<absolute-claude-settings-file>' --offline
```

Each helper run prints exactly one value-free line on stdout; it never prints
settings bytes, paths, digests, or identities. Flags must appear exactly in the
order shown, once each, with no `--flag=value` forms.

| Exit | Output | Meaning |
|---:|---|---|
| 0 | `ok` | Done. `verify` answers `ok` only for a sealed backup. |
| 1 | `internal_failure`, `canceled`, `signal_quit` | Panic, interruption, or quit; no values are printed. |
| 2 | `invalid_grammar` | Wrong operation, flag, order, or missing `--offline`. |
| 3 | `unsafe_path_or_manifest`, `recovery_blocked`, `backup_not_sealed` | Non-canonical or symlinked path, tampered or unknown backup content, an ambiguous recovery record, or `restore` from a captured-but-unsealed backup. |
| 4 | `settings_writer_active`, `maintenance_busy` | A Claude process or open handle is visible, or another helper run holds the lock. |
| 5 | `io_or_fsync_failure` | A write, rename, or fsync failed. |
| 6 | `preflight_unavailable` | Liveness could not be proven, or not running on Darwin. |
| 7 | `settings_changed` | The settings file no longer matches the sealed state; nothing was changed. |

A restore interrupted by a crash leaves a recovery record beside the settings
file; the next `capture`, `seal-current`, or `restore` for that path finishes
it first. Stable, non-secret `.codex-proxy-settings-path-lock-<digest>` (beside
the settings file) and `.codex-proxy-settings-backup-lock-<digest>` (beside the
backup directory) files remain after success; leave them. Never edit the
backup directory by hand. The helper never reads or changes Claude credentials.

## Legacy 409: start a fresh conversation

HTTP 409 `legacy_thinking_provenance_unavailable` means a conversation carries
a pre-gateway thinking block the embedded compatibility record cannot
attribute. Start a fresh conversation. Only before `2026-10-31T23:59:59Z` may an
operator instead stop the proxy, rerun the Phase 0 compatibility probe against
the isolated port `11001` and a staging directory, review and guarded-install
the generated fixture/record pair, rebuild, and restart (see
[`PHASE0-GO-NO-GO.md`](PHASE0-GO-NO-GO.md)). At or after the cutoff reprobe is
not an option. Never edit the embedded artifacts, extend `not_after`, revert
the state, disable validation, or forward the ambiguous block. The record was
captured on Claude Code `2.1.282`; since the cutoff it applies to no build, and
nothing else depends on the Claude Code version, so keep Claude Code updated.

## Error diagnostics

Correlate Claude's displayed `request_id` with the local record:

```bash
tail -n 20 '<absolute-data-dir>/diagnostics/errors.jsonl'
```

`provider.kind` and `provider.code` identify the safe failure class;
`stream.last_event`, `frames`, `bytes`, `elapsed_ms`, and `committed` locate a
stream failure. Handoff and terminal outcomes are recorded as closed codes
only. Records exclude all message content, handoff summaries, tool
input/output, credentials, account IDs, headers, signatures, and encrypted
reasoning. Do not replace this mechanism with raw request-body logging.

Optional Sentry reporting is enabled only when the server process receives a
`SENTRY_DSN`; it sends the same sanitized error-only record with PII, tracing,
attachments, breadcrumbs, and HTTP request capture disabled. Keep the DSN out of
shell history and checked-in files. Set `error_diagnostics_enabled: false` after
the initial debugging period to disable both sinks.

## Readiness and startup ID

`/ready` is local-only: 503 means storage, configuration, client-key lookup,
the dispatcher, or the Anthropic transport failed, named in `local`. Codex
account status never makes the gateway unready. `/health` returns the
per-process `startup_id`; compare it before and after a restart to confirm
which process answered.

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

Capture the new plaintext once into an approved secret manager. Updating the
key in Claude Code settings is a settings change: capture, edit
`ANTHROPIC_CUSTOM_HEADERS` manually, and seal, as in the manual procedure
above. Validate it with one authenticated, non-inference model-list request
before revoking the old ID. Revoked plaintext cannot be reactivated.

## Codex subscription credential refresh

When a Codex provider reports `needs-reauth` (native Claude traffic continues):

1. Reauthenticate the intended Pro or Enterprise source outside the proxy.
2. Confirm the other subscription still uses a distinct source file and
   account.
3. Stop `serve` cleanly and verify the process has exited.
4. Re-run `auth import` for only the affected subscription.
5. Check `auth status`, then restart `serve`.

Refresh operations use persistent `0600` per-subscription advisory-lock files
in the data directory; do not delete or replace them while a process runs.
There is no supported CLI to delete an encrypted subscription row or rotate
`credentials.key`/`signature.key` in place. Never edit SQLite manually except
for the reviewed migration-12 preflight step above. If a master key may be
compromised, revoke the upstream sessions, stop the proxy, quarantine the
entire exact data directory, initialize a fresh one, and re-import both
accounts under an explicitly reviewed incident plan.

## Live validation limits

Live development validation runs a separate server on `127.0.0.1:11001` with a
staging `DATA_DIR`; it never stops, replaces, or targets the normal `:10001`
process and never edits global settings. Zero Enterprise-bearing inference is
authorized: Codex validation uses one exact Pro-generated alias; the bare `gpt`
overflow alias, `gpt-ent`, Enterprise-generated aliases, and the
`/s/enterprise` pin are forbidden. The three historical Enterprise ledgers are
consumed, none passed, and they are never reset or reused; see
[`internal/acceptance/README.md`](../internal/acceptance/README.md).

The earlier Claude Code `2.1.273` and Agent SDK `0.3.274` Pro-pin recipes used
a command-scoped API-key variable and are retired; do not reuse them.

## Safe cleanup and decommissioning

- `make clean` removes only `bin/codex-proxy` and Go test cache. It does not
  delete `$DATA_DIR`, config, backups, or source auth files.
- For a recoverable local cleanup, stop the server and move the entire exact
  data directory to a named quarantine path on encrypted storage. Do not use a
  wildcard and do not move only the DB or only a key. Leave the lock sidecar.
- Before permanent destruction, verify a restore from the intended backup,
  revoke all `cdx_` IDs and upstream sessions, and obtain explicit owner
  approval for the exact data and backup paths.
- Never delete, rename, chmod, or rewrite either source credential file as part
  of proxy cleanup.
- Logs and usage are pruned at startup and periodically according to
  `settings.log_retention` and `settings.usage_retention`.

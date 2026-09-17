# Operations runbook

This runbook covers the local-only v1 data set. Commands use placeholders and
must be run only against the exact reviewed paths. Never place a real client
key, OAuth token, credential-encryption key, or signature key on a command line
or in shell history.

## State inventory

With the default `DATA_DIR=./data`, the runtime state is:

| Exact path | Required mode | Backup as a set? |
|---|---:|---|
| `./data/` | `0700` | Yes |
| `./data/codex-proxy.db` | `0600` | Yes |
| `./data/codex-proxy.db-wal` | `0600`, when present | Yes |
| `./data/codex-proxy.db-shm` | `0600`, when present | Yes |
| `./data/credentials.key` | `0600` | Yes; it must match the encrypted DB rows. |
| `./data/signature.key` | `0600` | Yes; keep signature behavior stable across restarts. |

For a custom location, replace `./data` with the exact absolute `DATA_DIR`.
The Pro source `/Users/ppatel/.codex/auth.json` and Enterprise source
`/Users/ppatel/.codex/auth.accel.json` are not part of proxy state and are never
changed or removed by this runbook.

## Safe shutdown

For a foreground process, press `Ctrl-C`. For a supervised process, send
`SIGTERM` to the exact PID recorded by that supervisor. Do not use a broad
`pkill` pattern. The server stops accepting work, cancels lifecycle probes,
closes idle upstream connections, and has a 10-second graceful HTTP shutdown
window.

Before copying or moving state, confirm the process has exited and no process
has the exact database open:

```bash
lsof '<absolute-data-dir>/codex-proxy.db'
```

No output is the expected stopped state. Do not continue an offline backup or
restore while the file is open.

## Offline backup

Back up the complete data directory, not individual files selected from
different moments. This keeps SQLite sidecars and both keys in the same
snapshot. Store the archive on encrypted storage with access restricted to the
operator.

```bash
umask 077
tar -C '<absolute-parent-of-data-dir>' \
  -cpf '<absolute-backup-dir>/codex-proxy-data.tar' \
  '<data-dir-name>'
```

Verify that the archive contains the expected relative names without printing
file contents:

```bash
tar -tf '<absolute-backup-dir>/codex-proxy-data.tar'
```

At minimum it must contain `codex-proxy.db` and `credentials.key` beneath the
data directory. It should contain `signature.key` after thinking continuity has
been initialized. Preserve any `-wal`/`-shm` files that exist in the stopped
snapshot; do not combine them with a database from another backup.

## Offline restore

1. Stop the proxy and verify the exact destination DB is not open.
2. Keep the existing destination recoverable; do not overwrite it in place.
3. Extract the one selected archive into an empty staging parent.
4. Verify the directory is ordinary (not a symlink), then enforce `0700` on it
   and `0600` on the DB, sidecars, and key files.
5. Move the staged directory to the exact configured `DATA_DIR` as one unit.
6. Start the proxy with the reviewed `CONFIG_PATH` and validate local state
   before any inference.

Mode checks after restore:

```bash
stat -f '%Sp %N' '<absolute-data-dir>'
stat -f '%Sp %N' \
  '<absolute-data-dir>/codex-proxy.db' \
  '<absolute-data-dir>/credentials.key' \
  '<absolute-data-dir>/signature.key'
```

Validation after startup:

```bash
DATA_DIR='<absolute-data-dir>' ./bin/codex-proxy auth status
curl --fail --silent 'http://127.0.0.1:10001/health'
curl --silent --write-out '\nHTTP %{http_code}\n' 'http://127.0.0.1:10001/ready'
```

If encrypted rows and `credentials.key` do not match, startup fails closed. Do
not fix that by deleting or replacing the key. Stop and select the matching
backup set.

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

Capture the new plaintext once into an approved secret manager without placing
it on a command line. Validate it on `/health` plus one authenticated,
non-inference model-list request before revoking the old ID. Revoked plaintext
cannot be reactivated or recovered.

The optional `--pin-subscription` issuance field is metadata only in v1. A
client that must stay on one account must use the corresponding `/s/pro` or
`/s/enterprise` base URL.

## Subscription credential refresh

When a provider reports `needs-reauth`:

1. Reauthenticate the intended Pro or Enterprise source outside the proxy.
2. Confirm the other subscription still uses a distinct source file and
   account.
3. Stop `serve` cleanly and verify the process has exited.
4. Re-run `auth import` for only the affected subscription and its exact changed
   source path.
5. Check `auth status`, then restart `serve` with the reviewed config so its
   boot probe reloads the selected subscription immediately. Waiting for the
   next configured probe is valid but not the preferred operator path.

Import is atomic and advances only the selected subscription's generation. The
source file remains read-only. `auth probe --subscription <name>` is a live
refresh operation, not reauthentication; use it only intentionally.

There is no supported CLI to delete an encrypted subscription row or rotate
`credentials.key`/`signature.key` in place. Never edit SQLite manually. If a
master key may be compromised, revoke the upstream sessions, stop the proxy,
quarantine the entire exact data directory, initialize a fresh data directory,
and re-import both accounts under an explicitly reviewed incident plan.

## Safe cleanup and decommissioning

- `make clean` removes only `bin/codex-proxy` and Go test cache. It does not
  delete `$DATA_DIR`, config, backups, or source auth files.
- For a recoverable local cleanup, stop the server and move the entire exact
  data directory to a named quarantine path on encrypted storage. Do not use a
  wildcard and do not move only the DB or only a key.
- Before permanent destruction, verify a restore from the intended backup,
  revoke all `cdx_` IDs and upstream sessions, and obtain explicit owner
  approval for the exact data and backup paths.
- Never delete, rename, chmod, or rewrite either source credential file as part
  of proxy cleanup.
- The intended final policy prunes logs and usage at startup and periodically
  according to `settings.log_retention` and `settings.usage_retention`.
  Validate both pruning paths on the integrated release; configured durations
  alone are not deletion evidence. Raw prompts and secret material must never
  be retained.

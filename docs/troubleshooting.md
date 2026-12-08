# Troubleshooting

[Documentation index](README.md) · [Operations](OPERATIONS.md)

Start in an **independent Terminal**. Do not depend on a broken proxy connection
to obtain the next repair command. Commands below use the default root/port;
substitute the selected installation's values if different.

```bash
"$HOME/.codex-proxy/gatewayctl" status
curl --fail --max-time 3 http://127.0.0.1:10001/health
curl --silent --max-time 3 --write-out '\nHTTP %{http_code}\n' http://127.0.0.1:10001/ready
```

Manual service installations use `make status` and `make doctor` from the
checkout. `gatewayctl` is created by the automated installer, not by Make.

| Symptom | Check / interpretation | Safe next step |
|---|---|---|
| Connection refused at localhost | No listener, wrong port, or service intentionally stopped | Use `gatewayctl recover` / `make start`; inspect status/logs if startup fails. |
| `/health` 200, `/ready` 503 | Process is alive but a local dependency is not ready | Read the sanitized `local` component codes; fix that config/storage dependency rather than reauthenticating blindly. |
| `/ready` 200, Codex unavailable | Local readiness does not require working Codex logins | Inspect provider status and exact aliases; the fresh installer intentionally has a stricter two-account gate. |
| Gateway request returns 401 | Missing/wrong/duplicate local key header, or key belongs to another data store | Check selected store and key ID. Do not substitute the local key into `ANTHROPIC_AUTH_TOKEN`. |
| Native upstream authentication fails | Claude login is missing/expired, or API-key/token override displaced it | Use Claude's own login interface; remove unintended auth overrides from the applicable settings/shell. |
| `needs-reauth` provider status | Imported refresh chain is invalid or unusable | Make a new dedicated login and use stopped-service `reauth`; do not copy another laptop's tokens. |
| New GPT family absent | Catalog compatibility version or account availability differs | Check installed YAML and current model listing. The installer uses tested `0.164.0`; an omitted daemon setting defaults to `0.152.1`. |
| “isn't recognized” but model answers | Client context metadata warning, not necessarily backend rejection | Use exact catalog IDs and the [context guidance](usage.md#models-and-context-windows). |
| Model error after typing an alias | A typo not in the catalog can take the native route | Copy the exact generated alias; don't invent `-fast` or `-extended[1m]` variants. |
| `data_dir_busy` | Another server/maintenance process holds the store | Identify and stop the exact holder. Never delete the lock sidecar to bypass it. |
| `signature_key_conflict` | Environment signature key differs from the existing key file | Restore the intended configuration/key relationship; do not regenerate keys to hide a mismatch. |
| `legacy_thinking_provenance_unavailable` / legacy 409 | The old conversation lacks accepted thinking provenance | Start a fresh conversation. The old compatibility-reprobe window is closed. |
| Router command absent | Plugin is not loaded/enabled or the build is incompatible | Check local loader configuration, reload/open a fresh session, then `/agent-routing status`. |
| Router refuses policy/model selection | Invalid markers/JSON, missing role, or forced-model conflict | Correct the policy/role or deliberate exception; do not silently fall back/replay. |
| `settings_writer_active` | Claude or an editor still appears to hold settings | Close all target-Mac sessions/editors and retry the offline step; never bypass the check. |
| Rollback reports newer edits | Settings/instructions no longer match the installer's recorded postimage | Preserve the new files; inspect the private backup and merge deliberately. Do not force-overwrite. |
| Package manifest mismatch | A shipped file changed, disappeared, or an extra file was added | Obtain/rebuild a fresh package. Do not edit the manifest to bless unknown contents. |
| Packaging output already exists | Safe refusal to overwrite a previous bundle | Use a new `MACOS_SETUP_OUTPUT` directory. |
| Install root/service already exists | Fresh setup does not upgrade/adopt | Use the existing wrapper, [operations](OPERATIONS.md), or the deliberate [adoption path](installation.md#adopt-existing-data). |

## Readiness is not a two-account acceptance test

Concrete existing behavior: `/ready` can return **200** while Pro is `ok` and
Enterprise is `needs-reauth`. Native Claude requests can still work. The
fresh-install gate sees **1 of 2** required Codex accounts usable and refuses the
Claude configuration merge; it does not turn that 200 into proof of a complete
installation. Reauthenticate the second account and rerun the configuration
step after the provider/catalog checks pass.

## Clean stops and automatic restart

The LaunchAgent uses `KeepAlive.SuccessfulExit=false`. A crash triggers restart
subject to a **10-second throttle**; a clean stop/SIGTERM can remain stopped.
This existing policy is intentional. Recover with:

```bash
"$HOME/.codex-proxy/gatewayctl" recover
```

Use `make start` for a manually installed service. Do not repeatedly reinstall
or kill every process whose name contains “proxy”.

## Settings rollback

For an automated installation, close Claude/editor writers, then:

```bash
"$HOME/.codex-proxy/gatewayctl" rollback-settings
```

This restores matching preimages, not the database or binary, and leaves the
gateway running deliberately. A successful rollback retires the active
transaction so `gatewayctl configure-claude` may be tried again. If you changed
one setting afterward, rollback refuses rather than erasing that edit; this
protection already existed in the reviewed standalone installer.

For manual settings changes use the [capture → edit → seal → verify procedure](OPERATIONS.md#manual-claude-code-settings-migration-and-rollback-darwin-only).
`verify` before `seal-current` returns `backup_not_sealed`; capture alone is not
a sealed rollback point. The helper has always enforced this order; the current
runbook corrects an earlier premature verification example.

## Collect useful diagnostics without leaking credentials

Record the gateway source/version, OS architecture, Claude/Codex versions,
selected model alias, timestamp, HTTP status, and sanitized error code. Status
output can include local paths and account-plan details: review before sharing.

Do not upload `client-key.txt`, `installation.json`, auth files, databases,
`credentials.key`, `signature.key`, Claude settings/instructions, settings
backups, or the entire setup log directory. The setup command log is private
because failed commands may include sensitive context. Never paste a client
key, OAuth token, JWT, authorization header, or raw prompt/tool history.

## Which version is this machine running?

On a current installation, `"$HOME/.codex-proxy/gatewayctl" version` answers
([details](usage.md#which-version-is-installed)). An installation made before that
command existed answers `unknown command`. These read-only checks identify what it
has; none of them contacts the gateway or opens a credential:

```bash
# Router role support: a count above 0 means the laborious-capable plugin.
grep -c laborious "$HOME/.codex-proxy/plugins/agent-model-router/hooks/policy.ts"

# Installer gate: a count above 0 means the Terra readiness requirement is present.
grep -c terra-normal "$HOME/.codex-proxy/setup/lib/setup_helpers.py"

# Exact fingerprint of the router policy code; compare it with the same command
# run on the machine you treat as current.
shasum -a 256 "$HOME/.codex-proxy/plugins/agent-model-router/hooks/policy.ts"
```

Concrete case: a Mac installed from the package built at gateway commit `4287e8d`
prints `0` for both `grep` commands, because the laborious role and the Terra gate
arrived later. The gateway binary on that Mac is still current, since the Go
source, `go.mod`, service script and base configuration did not change between
`4287e8d` and the laborious commit. Only the router plugin and the installer
helper are behind. Updating them is a manual copy of the router folder, then a new
Claude session, as in [Agent routing](agent-routing.md#upgrading-an-existing-installation-to-laborious).

See [error diagnostics](OPERATIONS.md#error-diagnostics) for safe error-only logs
and [decommissioning](OPERATIONS.md#safe-cleanup-and-decommissioning) before
removing an installation. A source checkout and a runtime store are not the same
thing; deleting the latter loses local credentials and usage history.

# Configuration

[Documentation index](README.md) · [Installation](installation.md)

The complete accepted YAML keys, environment variables, defaults, and validation
rules remain in the [canonical README configuration table](../README.md#configuration).
Unknown YAML keys fail startup. Do not add a second `settings:` mapping when
changing an existing setting.

## Three separate configuration layers

| Layer | What it controls | Apply a change |
|---|---|---|
| Gateway YAML | Subscriptions, generated catalogs, aliases, handoff, limits, retention | Review the installed config, then restart the gateway. |
| Installed-service settings / launchd plist | Port, data/config paths, binary, logs, label | Explicit service installation writes saved settings and a new plist; restart alone does not rewrite them. |
| Claude settings and routing policy | Base URL, local key header, plugin loading and child-model preferences | Use the confirmed offline installer merge or manual procedure; reopen Claude for loader changes. Routing order itself is reread on eligible new spawns. |

## Installed paths

For the automated setup's default root:

| Path | Purpose |
|---|---|
| `~/.codex-proxy/config.yaml` | Active gateway configuration |
| `~/.codex-proxy/data/` | Encrypted credential store, client-key hashes, catalogs and usage |
| `~/.codex-proxy/bin/` | Installed executables, independent of checkout builds |
| `~/.codex-proxy/proxyctl.env` | Saved operator/service settings |
| `~/.codex-proxy/installation.json` | Fresh installer's recorded port/root and labels |
| `~/.codex-proxy/client-key.txt` | Private plaintext client key for the installer/wrapper; never commit or share |
| `~/.codex-proxy/logs/` | Automated setup/service logs |
| `~/.codex-proxy/backups/` | Private backups and settings transaction records |
| `~/.codex-proxy/plugins/agent-model-router/` | Local router plugin |
| `~/Library/LaunchAgents/local.codex-proxy.gateway.plist` | User login service |

Manual `make service-install` uses `~/Library/Logs/codex-proxy/` for logs by
default, whereas the automated setup selects `<install-root>/logs/`. Run
`make config-show` or the installed `gatewayctl config` to see actual paths.
A custom automated root must be supplied to repository Make commands through
`CODEX_PROXY_STATE_DIR`; the installed wrapper already fixes its own root/label.

Service command precedence is explicit `CODEX_PROXY_*` overrides, then the last
installation's `proxyctl.env`, then defaults. Make forwards `PORT=`, `DATA_DIR=`,
`CONFIG_PATH=`, `BIN_PATH=`, `LOG_DIR=`, and `LABEL=` **when supplied on its command
line**. Bare shell `PORT` / `DATA_DIR` are deliberately ignored by the operator
utility, but the foreground daemon uses its documented environment.

For example, a service installed at port **10001** still listens on **10001**
after `make restart PORT=10002`: restart does not regenerate its plist, while
that command's health check looks at **10002** and can fail. This is existing
behavior. To deliberately change a manual service's port, use a reviewed
`make service-install PORT=10002` and update its client URL; do not mistake a
restart override for a persistent configuration change. For an automated
installation, also reconcile `installation.json`, client settings, and saved
service settings; the fresh installer is not a reconfiguration/migration tool.

The generated plist sets `PORT`, `DATA_DIR`, `CONFIG_PATH`, and a fixed system
`PATH`. Exporting `SENTRY_DSN` in an interactive shell does not place it in that
plist. The current service installer does not offer arbitrary extra environment
persistence; see [diagnostics](../README.md#diagnostics-and-sentry) before planning
a separate service-environment change.

## Authentication: three credentials, not one

1. **Claude subscription OAuth:** Claude Code owns it and sends it per request.
   The gateway forwards it only to Anthropic; it does not read the keychain,
   save that login, or choose a Claude account.
2. **Codex Pro / Enterprise credentials:** imported separately into the encrypted
   local store from dedicated external login homes. Never share one refresh chain
   across laptops, subscriptions, or a normal Codex CLI session.
3. **Local client key:** proves that Claude may use this local gateway. It is sent
   in `X-Codex-Proxy-Key`, stripped before upstream requests, and unrelated to the
   two providers' credentials.

The connection values are:

```text
ANTHROPIC_BASE_URL=http://127.0.0.1:10001/anthropic
ANTHROPIC_CUSTOM_HEADERS=X-Codex-Proxy-Key: <private-local-key>
CLAUDE_CODE_ENABLE_GATEWAY_MODEL_DISCOVERY=1
```

Keep `ANTHROPIC_API_KEY` and `ANTHROPIC_AUTH_TOKEN` **unset**: either overrides
Claude subscription authentication. Resolve conflicting shell/project settings,
not just the global file. The [manual offline procedure](OPERATIONS.md#manual-claude-code-settings-migration-and-rollback-darwin-only)
captures and seals settings safely; the fresh installer additionally backs up and
merges the routing policy. Neither path warrants printing secrets into diagnostics.

## Catalog version, models, and context

The fresh installer sets `settings.codex_client_version` to the tested **0.164.0**.
The daemon's omitted-value default is **0.152.1**. That value controls the version
advertised to the Codex catalog and transport; it does not install that CLI
release or pin Claude Code. Catalogs determine which generated aliases exist.

Use the exact aliases returned by `gatewayctl models` / `make models`. A
`-normal` suffix means default service tier and `-fast` means priority; these
are not reasoning-effort levels. Extended variants exist only when catalog data
supports them. `[1m]` is a client hint, not proof of a 1M backend capacity.

The installer changes neither default model nor context-window settings. See
[model selection and compaction](usage.md#models-and-context-windows) before
applying a global context override.

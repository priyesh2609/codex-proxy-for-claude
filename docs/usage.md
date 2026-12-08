# Everyday usage

[Documentation index](README.md) · [Troubleshooting](troubleshooting.md)

## Start a session

For an automated default installation:

```bash
"$HOME/.codex-proxy/gatewayctl" status
"$HOME/.codex-proxy/gatewayctl" models
claude
```

The login service normally starts automatically. If intentionally stopped,
start it from Terminal with `gatewayctl recover` (using the full path above).
After initial configuration, open a **new** Claude session so its plugin loader
and connection settings are current.

In Claude Code, select an exact advertised alias, for example:

```text
/model gpt-claude-pro-6-1-sol-normal
/model gpt-claude-pro-6-astra-normal
/model sonnet
```

These are catalog-dependent examples, not permanent availability promises.
Subscription-login clients in the tested builds can skip gateway discovery, so
the picker may omit Codex models even though typing the exact alias works.

## Account and provider selection

- Generated `gpt-claude-pro-*` aliases are bound to **Pro**.
- Generated `gpt-claude-ent-*` aliases are bound to **Enterprise**; use only with
  the organization's authorization.
- Native Claude model IDs use the Claude subscription currently selected by
  Claude Code. `/login` changes subsequent native requests because the client
  sends the new OAuth credential; the proxy does not fetch it from the keychain.
- The checked-in and automated configs do not define the old `gpt`, `gpt-pro`,
  or `gpt-ent` aliases. Do not rely on old examples from historical documents.
- The unpinned `/anthropic` base supports both providers. `/s/pro` and
  `/s/enterprise` routes are Codex-only; they are not interchangeable base URLs
  for a Claude subscription session.

A typo is consequential: if the catalog contains
`gpt-claude-pro-6-astra-normal` and the request instead names
`gpt-claude-pro-6-astra-nromal`, the second string is **not** an exact registered
Codex alias and follows the native path. It can then receive an upstream model
error rather than selecting Astra. This is pre-existing dispatch behavior;
copy aliases from the current listing. See the [route contract](../README.md#routes).

## Daily operator commands

Use the installed wrapper for automated setups, especially with a custom root.
Repository Make commands use the same operator utility but need the correct
`CODEX_PROXY_STATE_DIR` for a nondefault installation.

| Installed wrapper action | Repository equivalent | Effect |
|---|---|---|
| `status` | `make status` | Service state, paths, health and provider snapshot |
| `logs` | `make logs` | Recent service logs; review/redact before sharing |
| `start` / `recover` | `make start` | Start the installed service |
| `stop` | `make stop` | Intentional stop; returns at next login unless disabled |
| `restart` | `make restart` | Stop/start using the existing plist; reloads YAML |
| `models` | `make models` | List current aliases; wrapper uses its private key file, Make prompts with hidden input |
| `cli usage summary` | `make usage` | Recorded usage, not a remaining-quota guarantee |
| `cli auth status` | `make auth-status` | Imported credential state, not an inference test |
| `config` | `make config-show` | Resolved operator/service settings |
| `backup` | `make backup` | Briefly stop, back up, restart; use an independent Terminal |

Run wrapper actions with the full path, for example:

```bash
"$HOME/.codex-proxy/gatewayctl" cli usage summary
"$HOME/.codex-proxy/gatewayctl" backup
```

## Which version is installed?

```bash
"$HOME/.codex-proxy/gatewayctl" version
```

```text
package commit: faaa137013119868c5a5cf2228223733a4f5a481
package fingerprint: a4a96d5e70b6
router plugin: 0.2.0
codex compatibility version: 0.164.0
```

- **package commit** is the gateway source commit the installer package was built
  from. Compare it with `git rev-parse HEAD` in your clone, or with the commit in
  the package's own `SOURCE-PROVENANCE.json`.
- **package fingerprint** is the first 12 hex digits of the SHA-256 of that
  provenance file. It also covers the hash of every installer and router file, so
  it changes when only the installer changes while the commit stays the same. Two
  Macs with the same fingerprint were installed from identical packages.
- **router plugin** is the `version` in the plugin manifest; it was bumped to
  `0.2.0` with the laborious role.
- **codex compatibility version** is the catalog setting chosen at install time,
  not a gateway version.

A package built from uncommitted installer edits carries the last commit but a
different fingerprint, so compare the fingerprint, not only the commit.

This command exists only in installations made from a package built with it.
On an older installation `gatewayctl version` is forwarded to the service script,
which answers `unknown command`; use the manual checks in
[Troubleshooting](troubleshooting.md#which-version-is-this-machine-running).
Nothing in this command contacts the gateway, reads credentials, or needs it to
be running.

`make help` lists all repository targets. For full merged discovery rather than
only Codex IDs, the repository utility supports `MODELS_ALL=1 make models`.
Native entries can still be unavailable because native discovery needs valid
per-request Claude authorization; the endpoint may fall back to Codex-only data.

Do **not** stop the only gateway and depend on the next Claude turn to start it:
with port 10001 closed, that turn cannot reach a model. This dependency predates
the installer. Run a complete restart/backup/reauth command in an independent
Terminal, and keep `gatewayctl recover` available there. See
[Operations](OPERATIONS.md) for restore, upgrades, key rotation, and reauthentication.

## Switching providers mid-conversation

A provider change can trigger a bounded summary from the previous provider;
it is not a free replay of the entire conversation. For example, moving from
native Sonnet to a Pro Astra alias can make one source-provider summary request
before the target response, consuming real source-provider usage. Existing
handoff behavior is unchanged by the setup tooling.

Session binding and thinking continuity are isolated by provider/account and
agent. Restarting the gateway loses memory-only handoff/SigStore state. If a
legacy history is rejected with `legacy_thinking_provenance_unavailable`, start
a fresh conversation; do not retry the retired compatibility-capture procedure.
See [handoff and thinking](../README.md#sessions-handoff-and-thinking).

## Models and context windows

An **“isn't recognized”** warning is not necessarily an upstream rejection.
The tested Claude client does not learn custom context limits from discovery.
A real standard alias can work while Claude assumes a larger window.

Measured examples from the catalog used during validation were **272K** for
Astra standard, **500K** for 6.1 Sol/Terra standard, and **872K** for extended
variants. These are observations, not durable limits; inspect current metadata.
If Claude assumes **1,000,000** for a **272,000** model, its assumption exceeds
the backend by **728,000** tokens, so compaction can happen too late. This is
pre-existing client behavior, not a packaging regression.

Leave the warning alone if that is your preference. For deliberate tuning,
Claude Code 2.1.288+ supports per-model `/autocompact`; use a threshold below the
actual model window and its required reserve. A measured extended-model probe
used `/autocompact 761200`; do not copy that onto a 272K standard model.
`CLAUDE_CODE_MAX_CONTEXT_TOKENS=272000` was tested for standard aliases, but a
global setting can constrain other models and did not alone fix `[1m]` aliases.
The installer applies **no** context override. The
[canonical warning explanation](../README.md#the-isnt-recognized-warning-and-the-context-window)
has the detailed evidence and limitations.

For child-agent preferences, read [Agent routing](agent-routing.md); choosing
an interactive parent model is separate from choosing a subagent model.

## Upgrading an installed Mac without restarting the gateway

When only the router plugin, the installer copy or the `gatewayctl` wrapper changed
(the gateway Go source did not), update an installer-made Mac in place:

```bash
git pull
make package-macos-setup MACOS_SETUP_OUTPUT="$HOME/pkg-new"   # must be a new, absolute path
bash tools/macos-setup/upgrade-in-place.sh "$HOME/pkg-new/codex-gateway-mac-setup"
```

The script backs up the plugin, `setup/` and `gatewayctl`, validates and tests the
new plugin on a staged copy, then swaps by rename. It never stops or starts the
service, edits `~/.claude/settings.json` or `CLAUDE.md`, or replaces the gateway
binary. If the package's gateway source differs from the installed one it only
reports that; a gateway change still needs a rebuild and a restart you schedule.
Update the plugin before adding a `laborious` policy to `CLAUDE.md`: an older
plugin rejects that key with "Routing policy keys are missing or unknown".
Open a new Claude Code session afterwards; open sessions keep the old plugin code.

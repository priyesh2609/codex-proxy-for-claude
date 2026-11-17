# Installation

[Documentation index](README.md) · [Configuration](configuration.md) · [Troubleshooting](troubleshooting.md)

## Recommended: automated fresh Apple Silicon Mac

Run these steps in a **normal Terminal on the target Mac**, not inside a Claude
session that depends on the gateway. The installer is fresh-install-only: an
existing installation root, occupied port, or gateway LaunchAgent is refused,
not replaced. For an existing setup, use [adoption](#adopt-existing-data) below.

### 1. Prepare the Mac

- Use a native `arm64` shell (`uname -m`), not Rosetta or sudo/root.
- Install Apple's command-line tools with `xcode-select --install` if absent.
- Install [Homebrew](https://brew.sh) and activate its shell environment.
- Have Git/Make and Python 3.9+ available for packaging; `brew install python`
  provides a compatible Python. No Python packages need to be installed.
- Have private-repository access through your normal GitHub credential manager
  or SSH configuration. Never put a GitHub token into the clone URL.
- Have separate Pro and Enterprise/Business Codex accounts and a Claude
  subscription. The setup offers missing `mise`, `codex`, `claude-code`, and
  Python 3.10+ installation through Homebrew with confirmation.

The gateway has no Claude Code version pin. The optional router uses early-access
hooks APIs: its validator and tests run against the installed Claude build before
configuration. The known validation baseline is 2.1.325, not a minimum-version
promise.

### 2. Clone and assemble

```bash
git clone https://github.com/priyesh2609/codex-proxy-for-claude.git
cd codex-proxy-for-claude
make package-macos-setup
cd dist/macos-setup/codex-gateway-mac-setup
bash setup.sh --check
bash setup.sh
```

`--check` is read-only. On a fresh machine it may report missing dependencies;
`bash setup.sh` offers supported Homebrew packages after the Apple tools and
Homebrew prerequisites are satisfied.

Packaging does not install anything. It exports gateway source from local
`HEAD` and records allowlisted installer hashes in `SOURCE-PROVENANCE.json`.
Uncommitted gateway changes and untracked files are not exported. The output
directory must be new. For another build, from the repository root:

```bash
make package-macos-setup MACOS_SETUP_OUTPUT="$PWD/dist/macos-setup-next"
```

Do not run `tools/macos-setup/setup.sh` directly: the runnable payload and
checksum manifest exist only in the generated package.

Alternatively, transfer the generated `.tar.gz` and `.sha256` files to the
other Mac. Verify the sidecar with `shasum -a 256 -c`, extract into an empty
folder, and run its `setup.sh`. Checksums detect corruption, not replacement of
both files by an attacker. See the [full runbook](../tools/macos-setup/RUNBOOK.md).

### 3. Answer the prompts

| Input | Default or action |
|---|---|
| Installation root | New `$HOME/.codex-proxy` directory |
| Port | `10001`, if free |
| Key owner/device labels | Local names such as `operator` / `work-mac`; no password or email needed |
| Codex compatibility version | Tested value `0.164.0` |
| Pro and Enterprise auth | `login` in two separate dedicated `CODEX_HOME` directories, or dedicated target-Mac auth-file paths |
| Final settings merge | Confirm only after closing all Claude sessions and settings editors |

Sign into Claude separately using `claude auth login`. Browser sign-ins and
Apple/Homebrew setup are intentional human steps; no credentials belong in chat.

The installer builds with Go **1.25.14**, imports both accounts, creates a fresh
client key, installs the LaunchAgent, and requires local readiness **plus both
provider statuses and the expected catalog aliases**. Only then does it offer
the backed-up, offline Claude settings and routing-policy merge. It sends no
inference prompts.

Do not copy the first laptop's database or refresh-token chain. With two laptops
holding token T1, laptop A can rotate to T2 while B still presents T1 and receives
a refresh failure. Separate target-Mac logins avoid that conflict. This was
already a gateway constraint, not a new installer restriction.

### 4. Verify and start using it

For the default installation:

```bash
"$HOME/.codex-proxy/gatewayctl" status
"$HOME/.codex-proxy/gatewayctl" models
curl --fail --max-time 3 http://127.0.0.1:10001/ready
```

Open a new Claude session and run `/agent-routing status`. Choose a model from
the actual model listing; see [Usage](usage.md). A normal test prompt spends real
account usage, so run it deliberately on an account you are authorized to use.

The service starts at **user login**, not before login. A real target-Mac
installation, browser login, reboot, and Enterprise inference remain operator-run
validation; local hermetic tests do not prove those steps.

## Manual service installation

Use this for a consciously reviewed configuration that does not fit the dual-account
fresh installer, or if you do not want automated Claude settings/router setup.
You need mise/Go, Python 3 for operator utilities, `curl`, `lsof`, `plutil`,
`launchctl`, and `shasum`, plus external Codex logins.

```bash
mise install
make build
make service-install
make config-show
```

This starts a service immediately and seeds `~/.codex-proxy/config.yaml` once.
Review that installed YAML. To request the tested newer Codex catalog, set
`settings.codex_client_version: "0.164.0"` in its existing `settings` mapping;
the daemon's omitted-value default remains `0.152.1`. Then `make restart`.
Select the subscriptions you actually use; consult the canonical
[configuration reference](../README.md#configuration).

Create separate external login homes, for example:

```bash
CODEX_HOME="$HOME/.codex-proxy-login-pro" codex login
CODEX_HOME="$HOME/.codex-proxy-login-enterprise" codex login
make reauth SUBSCRIPTION=pro AUTH_FILE="$HOME/.codex-proxy-login-pro/auth.json"
make reauth SUBSCRIPTION=enterprise AUTH_FILE="$HOME/.codex-proxy-login-enterprise/auth.json"
make keys-issue KEY_USER=operator KEY_DEVICE=work-mac
make status
```

Run only the imports for configured subscriptions. Do not use those login homes
for normal Codex tasks afterward. `reauth` stops/imports/restarts the service;
execute it from an independent Terminal. Key issuance displays the key once:
store it privately, never paste it into chat or a command. `make models` accepts
it through hidden interactive input.

Follow the [manual offline settings procedure](OPERATIONS.md#manual-claude-code-settings-migration-and-rollback-darwin-only).
Manual service installation does **not** install the optional routing plugin
or merge Claude settings. Never set `ANTHROPIC_API_KEY` or
`ANTHROPIC_AUTH_TOKEN` to the proxy key; the subscription-preserving route uses
`X-Codex-Proxy-Key`.

## Adopt existing data

Do not run the fresh installer against an existing directory. Identify the
current binary, config, data directory, and process first. Stop the exact holder
from an independent Terminal, then use the reviewed
[service adoption procedure](OPERATIONS.md#run-at-login-and-day-to-day-operation-macos):

```bash
make service-install DATA_DIR='<absolute-existing-data-dir>' CONFIG_PATH='<absolute-config.yaml>'
```

The service installer backs up existing data before migration and refuses a
busy store. It can replace a service with the selected label, unlike the fresh
setup wrapper, so review its resolved settings first. Schema 12 is forward-only;
never open upgraded data with the old v1 binary. See [upgrade and rollback](OPERATIONS.md#upgrade-to-schema-12).

## Recovery independent of Claude

```bash
"$HOME/.codex-proxy/gatewayctl" recover
```

After closing Claude and settings editors, the automated setup can undo only
its settings/instructions transaction:

```bash
"$HOME/.codex-proxy/gatewayctl" rollback-settings
```

It refuses to overwrite newer edits and deliberately leaves the gateway running.
For partial installation, use the [full runbook](../tools/macos-setup/RUNBOOK.md)
rather than deleting the installation root and losing its credentials/backups.

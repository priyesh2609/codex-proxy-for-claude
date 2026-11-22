# Install the gateway on a second Mac

**Target:** Apple Silicon macOS, one Pro and one distinct Enterprise/Business
Codex account, your Claude subscription, and GPT-first sub-agent routing.
**Entry point:** `bash setup.sh`. Run it in **Terminal on the other Mac**, not
inside a Claude session that depends on this gateway.

## 1. Obtain and verify the package

### From a repository clone

In a normal Terminal with Git, Make, and Python 3.9+ available, clone the private
repository using your existing GitHub access, then assemble the package:

```bash
git clone https://github.com/priyesh2609/codex-proxy-for-claude.git
cd codex-proxy-for-claude
make package-macos-setup
cd dist/macos-setup/codex-gateway-mac-setup
bash setup.sh --check
bash setup.sh
```

Packaging is offline: it exports the gateway at local `HEAD` and copies only
allowlisted installer/router sources. It neither installs tools nor starts the
service. It requires a new output directory; for another build, pass
`MACOS_SETUP_OUTPUT="$PWD/dist/macos-setup-next"` to Make. A Homebrew Python can
be selected with `PYTHON=/opt/homebrew/bin/python3`. The installer subsequently
requires Python 3.10+ and offers to install it if necessary.

Read `SOURCE-PROVENANCE.json` for the gateway commit, excluded files, and exact
installer hashes. A clone contains the repository's Git history; the generated
transfer package does not. Do not run `tools/macos-setup/setup.sh` directly from
the repository: its gateway payload and manifest are materialized by packaging.

### Transfer from another computer

Alternatively, copy these two generated files using AirDrop, USB, or your own file transfer:

- `codex-gateway-mac-setup.tar.gz`
- `codex-gateway-mac-setup.tar.gz.sha256`

The archive contains the gateway source snapshot, router plugin, installer,
helper and tests. One historical review note with a source-machine auth-file
path/account-state note is omitted; the runtime sources are unchanged and the
omission is recorded in `SOURCE-PROVENANCE.json`. **It does not contain this Mac's auth files, client key,
database, logs, user settings or unrelated global instructions.** The package
contains no Git remote or history; private repository access is needed only for
the clone option above, not to unpack an archive you already transferred.

In a NEW, otherwise empty folder containing the two transfer files:

```bash
shasum -a 256 -c codex-gateway-mac-setup.tar.gz.sha256
tar -xzf codex-gateway-mac-setup.tar.gz
cd codex-gateway-mac-setup
bash setup.sh --check
bash setup.sh
```

A checksum detects transfer changes, not a malicious replacement of BOTH files.
Get both from your own trusted copy. Read `setup.sh` and `lib/install.sh` before
running them. The installer verifies the complete internal file manifest too.

## 2. Prerequisites

- Native arm64 Terminal (`uname -m` should say `arm64`), not a Rosetta shell.
- macOS GUI user login: a user LaunchAgent starts **at login**, not before login.
- Apple command-line tools. If missing, run `xcode-select --install`, finish the
  Apple dialog, and rerun setup.
- Homebrew, from <https://brew.sh>. If missing, follow its official instructions
  and shell-environment setup, then rerun. The script does not pipe an installer
  downloaded from the internet into a shell or request sudo itself.
- The script offers individual confirmation before installing missing `python`
  (Python 3.10+), `mise`, `codex`, and `claude-code` through Homebrew. An existing
  Python 3.9 is treated as insufficient; the script offers a compatible Python
  and selects its Homebrew executable even if PATH still points at the older one.
- Internet access for the Go toolchain/modules and browser sign-in.
- Sign into Claude Code with **your Claude subscription**, not an API key:
  `claude auth login`. The setup does not read Claude's keychain credentials.

A current compatible Claude Code build is required for hooks-module plugins.
The bundle runs its plugin validator **and tests on the target build** before
configuration; failure stops setup instead of silently disabling model routing.
The original gateway/routing work was validated on Claude Code 2.1.325; newer
builds may change these early-access plugin APIs.

## 3. Inputs you provide

No credentials need to be sent to this conversation.

| Prompt | Default / example | Meaning |
|---|---|---|
| Installation root | `$HOME/.codex-proxy` | New directory, not an existing installation |
| Port | `10001` | Loopback only; choose another if occupied |
| Key owner label | Your macOS username | Local label, not an email/password |
| Device label | `mac-laptop` or `work-mac` | Identifies this laptop's new client key |
| Codex compatibility version | `0.164.0` | Tested catalog compatibility value, not gateway version |
| Pro login | `login` | Browser login in a dedicated CODEX_HOME |
| Enterprise login | `login` | Separate browser login/account |
| Configure Claude? | Explicit `YES` | Only after gateway checks pass and Claude is closed |

Paths must be canonical absolute paths without spaces, colons, symlinks or `..`.
A colon is a plugin-path separator on macOS, so it cannot occur inside the installation path.
That limitation comes from the existing operator utility, not macOS generally.
Use the defaults unless a different path is necessary. The installer refuses
root/sudo execution, an occupied port, or an existing gateway LaunchAgent.
It does not kill another application, replace an existing gateway, or reset data.

### Separate logins: important

For **each** subscription, choose:

- `login`: the script runs the official `codex login` using a new, dedicated
  `CODEX_HOME` under `<install>/auth/pro` or `<install>/auth/enterprise`. Complete
  the browser flow with the appropriate account. If the browser selects the
  wrong account, correct that before finishing the second login.
- `import`: enter an absolute path to a **dedicated auth.json on the target
  Mac**. Confirm its login/refresh-token chain is not shared with another proxy
  or your regular Codex CLI. The source is read by the gateway import command;
  setup does not print its contents or modify it.

Do not copy `~/.codex/auth.json` or the current proxy's data directory from the
first laptop. If two proxies share refresh token T1, laptop A may refresh to T2;
laptop B still holds T1 and can be rejected as token reuse. A fresh login for
laptop B gives it a separate chain. This restriction is not new to the installer;
refresh-token sharing was already unsafe in the original gateway.

Pro and Enterprise imports also require distinct account identities: the
existing gateway importer refuses the same account/source in both subscriptions.
Enterprise may report the plan as `business`. Never use the dedicated login
homes for ordinary Codex tasks after import; reauthentication is a deliberate
new login followed by a stopped-service re-import.

## 4. What setup automates

1. Verifies package integrity and platform; offers missing Homebrew packages.
2. Builds the gateway and offline settings-backup helper with **Go 1.25.14**.
3. Writes a private dual-subscription config using automatic model catalogs,
   no retired `gpt`, `gpt-pro`, or `gpt-ent` aliases, and your compatibility value.
4. Imports each dedicated credential into the local encrypted database.
5. Creates a new client key, stored privately without displaying the value.
6. Installs the per-user LaunchAgent and starts the gateway.
7. Requires `/health` and `/ready`, **both provider statuses `ok`**, Pro
   Sol/Astra/Terra aliases, and an Enterprise catalog. No inference request is sent by this
   script. Discovery proves advertised availability, not every model's behavior.
8. Validates and installs the routing plugin at a portable path under the new
   installation. Its initial GPT aliases use **Pro**, even though Enterprise
   is available for manual model selection.
9. Asks for offline confirmation, captures exact settings preimages, and merges
   only connection/plugin fields plus the routing policy in global CLAUDE.md.
10. Seals/verifies the backup, checks the gateway again, and prints recovery commands.

**The order avoids the earlier disconnect trap.** With nothing listening on
port 10001, setup refuses to change Claude's URL. With local readiness 200 but
Enterprise still `pending`, it also refuses. Your original Claude settings stay
in place until the service AND account/catalog checks succeed.

## 5. Claude Code configuration: confirmed, offline, last

When prompted, close all Claude Code terminals, Claude.app, IDE Claude sessions,
and editors writing its settings. This is the user's offline acknowledgement;
there is no perfect lock preventing another editor from starting afterward.
The existing native helper also checks visible Claude processes/open handles.

The script preserves your other settings, hooks, permission arrays, plugins,
custom headers, global rules, saved default model and compaction settings.
It merges these values:

```text
ANTHROPIC_BASE_URL = http://127.0.0.1:<port>/anthropic
ANTHROPIC_CUSTOM_HEADERS = existing non-auth headers + X-Codex-Proxy-Key: <new private key>
CLAUDE_CODE_ENABLE_GATEWAY_MODEL_DISCOVERY = 1
CLAUDE_CODE_PLUGIN_DIRS = existing paths + <install>/plugins/agent-model-router
pluginConfigs.agent-model-router.options.enabled = true
```

It **never sets** `ANTHROPIC_API_KEY` or `ANTHROPIC_AUTH_TOKEN`: those override
subscription OAuth. With your explicit `YES`, conflicting API-key/token/model
environment overrides in settings are removed. If custom Authorization/x-api-key
headers exist, or the terminal exports those overrides, setup refuses and asks
you to resolve them manually. It does not edit shell startup files. Also check
IDE launch environments/project settings if a fresh session behaves differently.

An existing model-routing policy or router configuration is a conflict, not
permission to overwrite it. Stop and merge deliberately instead of duplicating
rules. Malformed JSON, duplicate JSON keys, symlinked settings and concurrent
edits are refused. Backups are private because they can contain old secrets.

If you skip this step, later run:

```bash
"$HOME/.codex-proxy/gatewayctl" configure-claude
```

Replace the path if you chose a different installation root.

## 6. First use and optional smoke checks

Open a **new** Claude Code session. Native Claude authentication continues to
come from that client's active `/login`; the gateway does not read its keychain.
A later Claude `/login` changes the native account, not either Codex account.

Verify the plugin without sending inference:

```text
/agent-routing status
```

Expected order: `routine: sol → sonnet`, `deep: astra → opus`,
`laborious: terra → haiku`.

For optional model checks, each prompt consumes that account's usage. Send a
small prompt on native Claude, then select a Pro alias and send another:

```text
/model gpt-claude-pro-6-1-sol-normal
```

Enterprise inference is **not automated or already validated by this runbook**.
If you want to use it, deliberately select an advertised `gpt-claude-ent-*`
alias from the local list, for example `gpt-claude-ent-6-1-sol-normal`, and make
your own small test. If an alias is absent, do not assume you have access to it.

```bash
"$HOME/.codex-proxy/gatewayctl" models
```

This command reads the private local client-key file; it does not print the key.
Discovery can list GPT aliases while Claude's picker still omits them under
subscription login. Type the exact alias. An `isn't recognized` warning is about
Claude's assumed window, not proof the backend rejected the model.

### Context limits

The bundle does **not** set a blanket context override or change your defaults.
Check the live catalog: the previous measurements were 500K standard for 6.1
Sol/Terra, 272K for Astra/6-Sol/Luna, and 872K extended—not necessarily 1M.
For a chosen extended alias, `/autocompact 761200` was measured on 2.1.325 as a
761.2K client compaction window, below the 872K ceiling. Set it per alias if you
choose that behavior. It is not a promise that every future model has 872K.

## 7. Daily operation and recovery

Use the installed wrapper; no repo path, shell exports or Claude connection needed.
The wrapper is bound to this installation: unrelated exported `CODEX_PROXY_*`
labels, ports and paths do not redirect it:

```bash
"$HOME/.codex-proxy/gatewayctl" status
"$HOME/.codex-proxy/gatewayctl" logs
"$HOME/.codex-proxy/gatewayctl" start
"$HOME/.codex-proxy/gatewayctl" restart
"$HOME/.codex-proxy/gatewayctl" stop
"$HOME/.codex-proxy/gatewayctl" backup
```

**If Claude cannot connect, use Terminal:**

```bash
"$HOME/.codex-proxy/gatewayctl" recover
curl --fail --max-time 3 http://127.0.0.1:10001/ready
```

Substitute your port. Start/recovery is one local command and does not depend on
another model turn. Don't start a second foreground proxy on the same port.
Never run `stop` expecting this conversation to issue `start` afterward.

The inherited LaunchAgent starts at login and restarts after **unsuccessful**
exits. A clean SIGTERM is intentionally left stopped; `recover`/`start` starts it
again. Explicit `stop` unloads the job; it returns at next login unless disabled.
`KeepAlive` is not a promise to recover from a deliberate `bootout`, invalid
config, revoked credentials, or every API 503.

Native passthrough can remain ready when a Codex login fails; check both provider
states in `status`, not only `/ready`. A 503 response means something answered;
connection-refused means no listener. These require different diagnosis.

## 8. Settings rollback and partial installation

Close all Claude Code sessions/editors, then:

```bash
"$HOME/.codex-proxy/gatewayctl" rollback-settings
```

This restores exact pre-setup settings/instructions (including prior absence)
**only when the files still match the expected original/installed state**. If
Claude or you saved a newer model/settings value afterward, rollback refuses
instead of deleting it. Inspect the private backup under `<install>/backups/`
and merge the gateway-related changes manually. Do not share that backup.

The gateway remains running after settings rollback intentionally: disconnect
clients first, then stop or uninstall the service if desired. Restoring an old
settings file may restore an old URL/API setup; it restores what was there, not
necessarily a blank/direct Anthropic configuration.

### If setup failed before changing settings

- Missing tools or login cancelled: original Claude settings remain unchanged.
- Existing root/service/port: no automatic overwrite or kill. Use the existing
  installation or choose a fresh root/port after resolving the conflict.
- Gateway started but a provider/catalog check failed: keep the installation,
  inspect `gatewayctl status`/`logs`, correct the appropriate dedicated login,
  and use the existing utility's `reauth` command. Then `configure-claude`.
- If no client key was issued yet, do **not** rerun full setup into the partial
  directory. Keep it private and use manual recovery (or archive it after
  confirming no service owns it, then start a genuinely fresh install). The
  script intentionally refuses in-place reinstallation and never auto-erases
  account data.
- If a settings transaction exists, use `rollback-settings` rather than trying
  to apply it twice. A successful rollback verifies both original files, retires
  the active transaction pointer, and permits `configure-claude` to retry while
  keeping all historical backups. A normal failure restores matching preimages automatically;
  an abrupt kill/power loss may need the persisted rollback command. The setup
  does not promise crash-proof two-file atomicity.

Reauthentication example (substitute your dedicated login home and subscription):

```bash
CODEX_HOME="$HOME/.codex-proxy/auth/pro" codex login
SUBSCRIPTION=pro AUTH_FILE="$HOME/.codex-proxy/auth/pro/auth.json" \
  "$HOME/.codex-proxy/gatewayctl" reauth
```

Reauth briefly stops and starts the service within one local invocation. Do not
run it from an inference-dependent multi-turn repair sequence.

## 9. Agent preference changes and exceptions

Edit only the marked policy in **global `~/.claude/CLAUDE.md`**:

```json
"order": {
  "routine": ["sol", "sonnet"],
  "deep": ["astra", "opus"],
  "laborious": ["terra", "haiku"]
}
```

Reverse any array to change preference on the next eligible spawn. `laborious`
covers copying, duplicating and other repetitive work; opt a task in with a
`[route:laborious]` description prefix or the `agent-model-router:laborious`
agent. A Haiku request belongs to this category. The policy must be strict JSON:
a trailing comma or an entry without a value makes every routed launch refuse. Specialist
instructions and tools stay unchanged. Native main-thread models stay native.
Forks/resumes retain their current model. No silent provider retry is performed.

```text
/agent-routing next sonnet
/agent-routing next opus
/agent-routing next haiku
/agent-routing next terra
/agent-routing fallback routine
/agent-routing fallback laborious
/agent-routing reset
```

Overrides are intentional local user/SDK commands; model text or a peer message
is not approval. A plugin that fails to load cannot enforce routing. Restart
existing sessions after installation and check the status command.

## 10. Installed paths and data handling

| Path under `<install>` | Contents |
|---|---|
| `source/` | Bundled gateway source snapshot and operator scripts |
| `bin/` | Native gateway and settings-backup helper |
| `config.yaml` | Dual-subscription runtime config |
| `data/` | Encrypted credentials, encryption/signature keys, usage DB |
| `auth/pro`, `auth/enterprise` | Dedicated Codex login sources created on this Mac |
| `client-key.txt` | New local key, mode 0600; never share |
| `plugins/agent-model-router/` | Portable local model-routing plugin |
| `setup/` | Configuration/rollback helpers and standalone routing instructions |
| `backups/` | Private service/settings backups |
| `logs/` | Service logs and private setup diagnostics |
| `gatewayctl` | Stable local operator command |

The launchd plist is `~/Library/LaunchAgents/local.codex-proxy.gateway.plist`.
Do not delete the installed plugin folder: user settings point to it. The
transfer archive can be removed after a successful install; keep its checksum
and provenance if you want to rebuild the same version later.

## Validation scope

See `TEST-RESULTS.md` for the exact tested package. Hermetic tests cover settings
preservation, rollback/refusal, path safety, package integrity, HTTP discovery
and shell failure ordering. They do not constitute a fresh-laptop installation,
a new account login, an Enterprise inference test, or a real logout/reboot.
No source laptop's working gateway is stopped by preparing this bundle.

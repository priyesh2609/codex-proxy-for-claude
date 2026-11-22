# Agent model router

A local, user-owned Claude Code plugin that selects the preferred model at
`agent.spawn`, instead of relying on every session to remember a CLI workaround.
The sole policy is the marked JSON block in global `~/.claude/CLAUDE.md`.
Reverse either `order` array to change preference; the next eligible launch
reads the edited block. The main conversation model is never changed.

## Behavior

Routine/Sonnet tasks select Sol; deep/Opus tasks select Astra; laborious/Haiku
tasks (copying, duplicating and other repetitive work) select Terra by the
initial policy. Existing specialist prompts, tools, cwd, effort and permissions
remain unchanged. Role agents `agent-model-router:routine`, `:deep` and
`:laborious` are also registered. Unknown agents need a `[route:routine]`,
`[route:deep]` or `[route:laborious]` prefix in their description; the router
does not infer roles from task prose.

The laborious role is optional as a unit (its order plus the `haiku` and `terra`
models). A policy without it still loads: Haiku is then left alone as it was
before, and `[route:laborious]` is refused. Update the plugin before editing a
policy to add it; an earlier plugin refuses the three-role policy.

A deliberate explicit model outside the families (`claude-fable-5-2`, for
example) is left alone. Forks inherit and resumed agents keep their original
model; the router reports these exemptions. A missing/invalid policy or forced-subagent
model setting refuses eligible launches. A resolved-model mismatch is reported;
no automatic fallback or replay occurs after a child starts.

## Intentional exceptions

- `/agent-routing status`: current order and session exceptions.
- `/agent-routing next sonnet` (or `opus`, `sol`, `astra`, `haiku`, `terra`): one
  eligible new spawn. A label the policy does not define is refused at once.
- `/agent-routing fallback routine` (or `deep`, `laborious`): second choice for
  that category until reset, useful after an actual provider failure.
- `/agent-routing reset`: clear session exceptions.

Mutating commands require user/SDK-host provenance, not a peer message or
plugin-generated command. These are routing controls, not a security boundary.
A concurrent attempt to consume one override may be refused; retry that launch.
A failed spawn consumes its one-use override rather than silently retrying it.

## Loading and validation

Development defaults to disabled. Enable only with `pluginConfigs` options
`enabled:true` and the matching local plugin loader. An optional `policyPath`
allows isolated tests without editing global instructions. Existing sessions
need restart or plugin reload; remote machines need their own installation.
Disabling plugins, source restrictions, or a module load failure can prevent
this plugin running at all. The startup notice and `/agent-routing status` are
checks of whether it loaded, not universal enforcement across all clients.

Run `claude plugin test <folder>` and `claude plugin validate <folder>`.
Tests and live acceptance must verify the actual child model AND parent
completion. No credentials or task text are logged by the plugin, only model
selection metadata. This local plugin is not published to a marketplace.

## Disable or roll back locally

To disable routing, set
`pluginConfigs.agent-model-router.options.enabled` to `false` in user settings
and restart affected sessions. To uninstall, remove only this plugin's path
from `env.CLAUDE_CODE_PLUGIN_DIRS` and only its `pluginConfigs` entry, then
restart. Keep other plugin paths/settings intact. The global preference section
may be restored from its installation backup, but do not restore the whole
settings file over newer unrelated changes. The installer records the backup
path in `<gateway-install>/configure-backup.txt`; use the gateway installer's
`gatewayctl rollback-settings` while Claude is closed. This transfer bundle
does not include the source machine's backup files.

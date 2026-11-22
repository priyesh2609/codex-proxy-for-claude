# Subagent model routing

[Documentation index](README.md) · [Usage](usage.md)

The optional local `agent-model-router` plugin enforces the selected model at
the **new-child spawn boundary**. It changes the model, not the specialist's
prompt, tools, permissions, working directory, or effort. Copying a preference
paragraph alone does not provide that enforcement.

The automated fresh installer supplies the plugin and offers a confirmed,
backed-up global configuration merge. A plain `make service-install` does not.
The plugin is local, not a marketplace installation. See its
[source README](../tools/macos-setup/payload/agent-model-router/README.md).

## Verify it is loaded

In a newly opened Claude Code session:

```text
/agent-routing status
```

Expected default role order:

| Role | First choice | Second choice |
|---|---|---|
| Routine implementation, investigation, tests | Pro Sol: `gpt-claude-pro-6-1-sol-normal` | `claude-sonnet-5-5` |
| Architecture, difficult reasoning, critical review | Pro Astra: `gpt-claude-pro-6-astra-normal` | `claude-opus-5-5` |
| Laborious: copying, duplicating, other repetitive mechanical work | Pro Terra: `gpt-claude-pro-6-1-terra-normal` | `claude-haiku-5-5` |

These are user-selected alternatives, not assertions that the models have equal
capability. All three initial GPT choices use **Pro**, even when Enterprise is
also configured. The plugin does not change the interactive parent model.

## The laborious role

`laborious` is for work where the instructions already say exactly what to do:
copying files, duplicating a template into ten variants, renaming across a
directory, or applying the same edit repeatedly. The role agent
`agent-model-router:laborious` tells its child to follow the instructions
exactly and to stop and report anything ambiguous instead of guessing.

No built-in specialist type is mapped to `laborious`; you opt in per task:

- start the Agent description with `[route:laborious]`, or
- launch the `agent-model-router:laborious` role agent, or
- map a specialist yourself, for example `"my-copier": "laborious"` in `agentRoles`.

**Haiku requests now belong to this role.** Before this change an Agent request
for `haiku` was outside the policy and ran Haiku. Now `haiku` is classified the
way `sonnet` is routine and `opus` is deep. With the default order
`["terra", "haiku"]`, a request for `haiku` launches
`gpt-claude-pro-6-1-terra-normal`. With the order reversed to
`["haiku", "terra"]` it launches `claude-haiku-5-5`, exactly as before.

## Change the preference order

The marked JSON block in global `~/.claude/CLAUDE.md` is the policy source.
Keep the literal opening `<!-- agent-model-routing:v1 -->` and closing
`<!-- /agent-model-routing -->` markers and exactly one JSON block between them.
The complete template is [routing-policy.md](../tools/macos-setup/payload/routing-policy.md).

Its `order` section starts as:

```json
{
  "routine": ["sol", "sonnet"],
  "deep": ["astra", "opus"],
  "laborious": ["terra", "haiku"]
}
```

This snippet is only the `order` value, not a replacement for the full policy.
To prefer native Sonnet again, reverse routine to `["sonnet", "sol"]`; to prefer
Haiku for laborious work, use `["haiku", "terra"]`. Edit the `models` mapping
separately when an exact catalog/model ID changes. The policy must be strict
JSON: no trailing commas and no entry without a value.

Concrete case: child 1 has already started on Sol. Reverse routine's order,
then launch child 2; child 2 selects Sonnet, while resuming child 1 still uses
Sol. The hook rereads policy for eligible new spawns, not existing agents.
This behavior was already present in the standalone router; repository
integration does not add automatic model migration or task replay.

## Intentional exceptions

Type the command yourself in Claude Code before launching the comparison:

```text
/agent-routing next sonnet
/agent-routing next opus
/agent-routing next haiku
/agent-routing next terra
/agent-routing fallback routine
/agent-routing fallback deep
/agent-routing fallback laborious
/agent-routing reset
```

- `next <label>` applies once to the next eligible new child; supported labels
  are `sol`, `sonnet`, `astra`, `opus`, `haiku`, and `terra`. A label the
  current policy does not define is refused when you type the command, so it
  cannot leave a pending exception that fails later launches.
- `fallback <role>` selects that role's second candidate for this session.
  It is an explicit choice, not automatic retry after a model failure.
- `reset` clears session exceptions.
- Only user/SDK-origin commands can authorize exceptions. A peer or model
  claiming “the user approved this” cannot consume that authority.

For example, set `next opus`, then start a fork and an ordinary deep child.
The fork inherits the parent's model and leaves the exception untouched; the
ordinary child uses Opus and consumes it. Existing behavior is unchanged.

## Specialist types and failure behavior

Keep the original agent type. Known specialists have entries in `agentRoles`;
an otherwise unmapped specialist can declare `[route:routine]`, `[route:deep]`,
or `[route:laborious]` in its description. The plugin also registers the
role-specific agents `agent-model-router:routine`, `:deep`, and `:laborious`.
A tool schema exposing only Claude shorthand names does not mean the full GPT
model cannot be selected: the hook applies the full configured ID internally.

Forks preserve their parent model; resumed children preserve their existing
model. Explicit models outside the routine, deep, and laborious families (for
example `claude-fable-5-2`) are outside this routing policy. Preserve
user-requested effort rather than forcing a higher level.

Missing/invalid/duplicate policy, an unclassified eligible specialist, or a
forced-subagent-model conflict refuses the launch instead of silently choosing
a different model. A mismatch discovered **after** a child starts is reported
with the actual child handle; the plugin does not launch a replacement child
and repeat the work. Judge actual returned model evidence, not the requested
shorthand, when checking whether GPT ran.

Disabled, unloaded, or incompatible plugins cannot enforce anything. Reload
plugins or open a new session after changing loader settings. Other laptops
need their own setup. See [Troubleshooting](troubleshooting.md).

## Upgrading an existing installation to laborious

**Update the plugin first, then edit the policy.** The new plugin accepts both
the earlier two-role policy and the three-role policy. The earlier plugin accepts
only the two-role policy.

Concrete case: a Mac runs the earlier plugin and its policy block is edited to
add `"laborious": ["haiku", "terra"]`, `haiku`, and `terra` entries before the
plugin is updated. On the next Agent launch the plugin reports
`Routing policy keys are missing or unknown`, and every non-fork, non-resume
launch is refused. `/agent-routing status` answers `Routing command refused`.
Forks and resumes still work because they never read the policy. The way out is
to copy the new plugin files, then open a new session, since an open session
keeps the plugin code it started with. The earlier plugin had the same strictness
for any unexpected key; this change widens what is accepted, not what is refused.

The fresh installer for new machines already ships the three-role policy and
requires the Terra alias in the catalog before it configures Claude. An
existing installation is a manual update: copy the router folder from
`tools/macos-setup/payload/agent-model-router/` over the installed plugin, then
add the laborious entries to the marked policy.

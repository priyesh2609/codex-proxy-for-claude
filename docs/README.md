# Documentation

Start with **[Installation](installation.md)** for a new Mac, then **[Usage](usage.md)**.
The recommended automated path targets an **Apple Silicon Mac**, two distinct
Codex accounts (Pro and Enterprise/Business), and Claude subscription login.

| Guide | Read it when you need to… |
|---|---|
| [Installation](installation.md) | Clone, build a setup package, install on a fresh Mac, or choose manual setup/adoption. |
| [Configuration](configuration.md) | Understand gateway YAML, installed-service paths, authentication, and Claude settings. |
| [Usage](usage.md) | Start Claude, choose models/accounts, inspect health, and use daily operator commands. |
| [Agent routing](agent-routing.md) | Prefer Sol/Astra/Terra for subagents, route laborious work, change the order, or request a native exception. |
| [Troubleshooting](troubleshooting.md) | Recover from startup, authentication, model-selection, or settings problems. |
| [Operations](OPERATIONS.md) | Back up, restore, upgrade, reauthenticate, rotate keys, or decommission safely. |
| [Development](development.md) | Build and test without real accounts, package releases, and review publication scope. |

## Choose one installation mode

- **Automated fresh Mac:** package the source and run the interactive installer.
  It creates a new installation, imports dedicated logins, enables login startup,
  and offers a backed-up Claude settings/routing merge **after** health checks.
- **Manual installed service:** use `make service-install`, then explicitly import
  accounts and configure Claude. This also supports deliberate adoption of an
  existing data directory; it is not the fresh installer.
- **Foreground development:** use `make run` with an isolated data directory and
  port. It is not a login service and does not share the service's default store.

For example, a key issued into checkout `./data` is not in the installed
service's `~/.codex-proxy/data`. Sending that key to the service returns 401.
This separation already existed; the new guides make it explicit. Use the key
and credentials belonging to the selected installation, or follow the deliberate
[adoption procedure](OPERATIONS.md#run-at-login-and-day-to-day-operation-macos).

## Canonical references

The [root README](../README.md) retains the detailed, tested contract:
[configuration](../README.md#configuration), [routes](../README.md#routes),
[runtime files](../README.md#runtime-files-and-fail-closed-behavior),
[handoff](../README.md#sessions-handoff-and-thinking), and
[verification](../README.md#verification-and-live-acceptance).
The [complete Mac installer runbook](../tools/macos-setup/RUNBOOK.md) covers
prompts, partial installation, recovery, and settings rollback.
[Deferred work](DEFERRED.md) records current scope limits.

## Historical material is not onboarding

`upstream/`, `superpowers/`, and [Phase 0 evidence](PHASE0-GO-NO-GO.md) preserve
prior designs, reviews, captures, and their original assumptions. Some contain
old model/version names and machine-specific paths. Keep their provenance and
hash-bound paths intact; use the current guides above to install or operate.
Historical live-test approvals and consumed ledgers do not authorize a new run.

The daemon remains **loopback-only**. A private source repository does not make
remote exposure safe and does not grant permission to use an organization's
Enterprise account. Follow subscription terms and organization policy.

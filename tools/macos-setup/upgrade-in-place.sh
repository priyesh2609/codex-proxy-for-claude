#!/bin/bash
# Upgrade the installer-managed pieces on THIS Mac WITHOUT touching the running gateway.
#
# Changes:   $ROOT/plugins/agent-model-router   (router plugin)
#            $ROOT/setup                        (installer copy used by gatewayctl)
#            $ROOT/gatewayctl                   (wrapper; adds `version`)
# Never:     stops/starts/restarts the service, edits ~/.claude/settings.json or CLAUDE.md,
#            rebuilds or replaces $ROOT/bin/codex-proxy, or touches $ROOT/data and credentials.
#
# Run from an ordinary Terminal (not inside Claude Code):
#   bash upgrade-in-place.sh /path/to/extracted/macos-setup-package [ROOT]
set -euo pipefail
set +x
umask 077

PKG=${1:-}
ROOT=${2:-$HOME/.codex-proxy}
die() { printf 'ERROR: %s\n' "$*" >&2; exit 1; }
info() { printf '%s\n' "$*"; }

[ -n "$PKG" ] || die "usage: bash $0 EXTRACTED_PACKAGE_DIR [ROOT]"
[ "$(uname -s)" = Darwin ] || die 'macOS only.'
[ "$(id -u)" != 0 ] || die 'Do not run as root.'
PKG=$(cd "$PKG" && pwd -P)
ROOT=$(cd "$ROOT" && pwd -P) || die "No install root at $ROOT"

for f in setup.sh lib/install.sh lib/setup_helpers.py payload/routing-policy.md SOURCE-PROVENANCE.json; do
  [ -f "$PKG/$f" ] || die "Package is incomplete: missing $f"
done
[ -d "$PKG/payload/agent-model-router" ] || die 'Package is incomplete: missing payload/agent-model-router'
for f in gatewayctl bin/codex-proxy; do
  [ -e "$ROOT/$f" ] || die "$ROOT does not look like an installer-managed root (missing $f)"
done
[ -d "$ROOT/plugins/agent-model-router" ] || die "Missing $ROOT/plugins/agent-model-router; this root was not set up by the installer."
[ -d "$ROOT/setup" ] || die "Missing $ROOT/setup; this root was not set up by the installer."
command -v claude >/dev/null 2>&1 || die 'claude CLI not found on PATH (needed to validate and test the plugin).'
mkdir -p "$ROOT/logs"

info "== Before: gateway state (read-only) =="
"$ROOT/gatewayctl" status || info '(status command returned non-zero; continuing, nothing is changed yet)'

if ! grep -Fq "$ROOT/plugins/agent-model-router" "$HOME/.claude/settings.json" 2>/dev/null; then
  info "WARNING: ~/.claude/settings.json does not reference $ROOT/plugins/agent-model-router."
  info "         The plugin may be loaded from another path; this script would update the wrong copy."
  printf 'Type YES to continue anyway: '
  IFS= read -r reply || die 'No input.'
  [ "$reply" = YES ] || die 'Cancelled; nothing changed.'
fi

info "== Gateway source check (report only; never rebuilt or restarted here) =="
if diff -rq -x bin -x .git "$PKG/payload/gateway" "$ROOT/source" >/dev/null 2>&1; then
  info 'Gateway source in the package is identical to the installed source: no rebuild or restart is needed.'
else
  info 'NOTE: the package gateway source differs from the installed source.'
  info '      This script does NOT apply it. A gateway change needs a rebuild plus a restart that you schedule.'
fi

TS=$(date +%Y%m%d-%H%M%S)
BK="$ROOT/backups/upgrade-in-place-$TS"
LOG="$ROOT/logs/upgrade-in-place-$TS.txt"
STAGE="$ROOT/.upgrade-stage-$TS"
mkdir -p -m 700 "$BK" "$STAGE"
trap 'rm -rf "$STAGE"' EXIT

info "== Backup -> $BK =="
cp -R "$ROOT/plugins/agent-model-router" "$BK/agent-model-router"
cp -R "$ROOT/setup" "$BK/setup"
cp -p "$ROOT/gatewayctl" "$BK/gatewayctl"

info '== Stage and verify the new router plugin (live copy untouched) =='
cp -R "$PKG/payload/agent-model-router" "$STAGE/agent-model-router"
{ claude plugin validate "$STAGE/agent-model-router" && claude plugin test "$STAGE/agent-model-router"; } >"$LOG" 2>&1 \
  || { tail -20 "$LOG"; die "New plugin failed validate/test on this Claude build. Nothing was changed. Log: $LOG"; }
if grep -Eq 'error TS[0-9]+|hooks module did not load' "$LOG"; then
  tail -20 "$LOG"; die "New plugin reported a type/API error. Nothing was changed. Log: $LOG"
fi
info 'Plugin validate + test passed.'

info '== Stage installer copy and wrapper =='
mkdir -m 700 "$STAGE/setup" "$STAGE/setup/lib" "$STAGE/setup/payload"
cp "$PKG/setup.sh" "$STAGE/setup/setup.sh"
cp "$PKG/lib/"*.py "$PKG/lib/"*.sh "$STAGE/setup/lib/"
cp "$PKG/payload/routing-policy.md" "$STAGE/setup/payload/"
cp "$PKG/SOURCE-PROVENANCE.json" "$STAGE/setup/"
# Generate the new wrapper with the package's own make_control into the staging dir.
( HERE="$PKG"; ROOT="$STAGE"; . "$PKG/lib/install.sh"; make_control )
[ -x "$STAGE/gatewayctl" ] || die 'Wrapper generation failed. Nothing was changed.'
bash -n "$STAGE/gatewayctl" || die 'Generated wrapper has a syntax error. Nothing was changed.'

info '== Swap (renames only; the service is not signalled) =='
mv "$ROOT/plugins/agent-model-router" "$ROOT/plugins/.agent-model-router.old-$TS"
mv "$STAGE/agent-model-router" "$ROOT/plugins/agent-model-router"
mv "$ROOT/setup" "$ROOT/.setup.old-$TS"
mv "$STAGE/setup" "$ROOT/setup"
mv "$STAGE/gatewayctl" "$ROOT/gatewayctl"
chmod 700 "$ROOT/gatewayctl"
# Old copies are already in $BK; remove the renamed duplicates.
rm -rf "$ROOT/plugins/.agent-model-router.old-$TS" "$ROOT/.setup.old-$TS"

info '== After =='
"$ROOT/gatewayctl" version || info 'WARNING: gatewayctl version failed; see rollback below.'
"$ROOT/gatewayctl" status || true

cat <<EOF

Done. The gateway process was not touched.

NEXT (in this order):
  1. Open a NEW Claude Code session (sessions already open keep the old plugin code).
  2. Only now put the 'laborious' policy into ~/.claude/CLAUDE.md. The old plugin rejects
     that key, which is what produced "Routing policy keys are missing or unknown".
  3. In the new session run: /agent-routing status
  4. Optional: $ROOT/gatewayctl models   (confirms the Terra alias exists on your account)

Rollback (also without a restart):
  mv "$ROOT/plugins/agent-model-router" "$ROOT/plugins/.bad"; cp -R "$BK/agent-model-router" "$ROOT/plugins/agent-model-router"
  mv "$ROOT/setup" "$ROOT/.setup.bad"; cp -R "$BK/setup" "$ROOT/setup"
  cp -p "$BK/gatewayctl" "$ROOT/gatewayctl"
EOF

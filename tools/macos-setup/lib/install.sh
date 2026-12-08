# Sourced only by setup.sh. Bash 3.2 compatible; no eval or shell-source config.
info() { printf '%s\n' "$*"; }
die() { printf 'ERROR: %s\n' "$*" >&2; exit 1; }
ask() { # result-variable prompt default
  local answer
  printf '%s [%s]: ' "$2" "$3" >&2
  IFS= read -r answer || die 'Input closed. No unattended defaults are applied.'
  printf -v "$1" '%s' "${answer:-$3}"
}
confirm() {
  local reply
  printf '%s Type YES: ' "$1" >&2
  IFS= read -r reply || return 1
  [ "$reply" = YES ]
}
helper() { "$PYTHON" -I -B "$HERE/lib/setup_helpers.py" "$@"; }
require_platform() {
  [ "$(uname -s)" = Darwin ] || die 'This package targets macOS only.'
  [ "$(uname -m)" = arm64 ] || die 'Use a native Apple Silicon terminal, not Intel/Rosetta.'
  [ "$(id -u)" != 0 ] || die 'Do not run setup with sudo or as root.'
  [ -z "${CLAUDE_CONFIG_DIR:-}" ] || die 'Custom CLAUDE_CONFIG_DIR is unsupported; use manual setup.'
}
find_python() {
  local candidate prefix
  PYTHON=""
  candidate=$(command -v python3 || true)
  if [ -n "$candidate" ] && "$candidate" -I -B -c 'import sys; raise SystemExit(0 if sys.version_info >= (3,10) else 1)' >/dev/null 2>&1; then
    PYTHON=$candidate; return 0
  fi
  if command -v brew >/dev/null 2>&1; then
    prefix=$(brew --prefix 2>/dev/null) || return 1
    candidate="$prefix/bin/python3"
    if [ -x "$candidate" ] && "$candidate" -I -B -c 'import sys; raise SystemExit(0 if sys.version_info >= (3,10) else 1)' >/dev/null 2>&1; then
      PYTHON=$candidate; return 0
    fi
    prefix=$(brew --prefix python 2>/dev/null) || return 1
    candidate="$prefix/libexec/bin/python3"
    if [ -x "$candidate" ] && "$candidate" -I -B -c 'import sys; raise SystemExit(0 if sys.version_info >= (3,10) else 1)' >/dev/null 2>&1; then
      PYTHON=$candidate; return 0
    fi
  fi
  return 1
}
check_only() {
  require_platform
  local tool missing=0
  for tool in brew mise python3 codex claude; do
    if command -v "$tool" >/dev/null 2>&1; then info "Found $tool"; else info "Missing $tool"; missing=1; fi
  done
  if ! xcode-select -p >/dev/null 2>&1; then info 'Missing Apple command-line tools (run xcode-select --install).'; missing=1; fi
  if find_python; then helper verify-package "$HERE"; else info 'Python 3.10+ is needed for package verification.'; missing=1; fi
  [ "$missing" = 0 ] || die 'Preflight found missing prerequisites. --install can offer Homebrew packages; see RUNBOOK.md.'
  info 'Preflight complete. No service or settings changed.'
}
ensure_dependencies() {
  require_platform
  if ! xcode-select -p >/dev/null 2>&1; then
    die 'Run xcode-select --install, complete the Apple dialog, then rerun. Nothing configured.'
  fi
  if ! command -v brew >/dev/null 2>&1; then
    die 'Install Homebrew from https://brew.sh and activate its shellenv, then rerun. No remote installer is piped into a shell here.'
  fi
  local tool formula
  for tool in python3 mise codex claude; do
    if [ "$tool" = python3 ]; then
      if find_python; then continue; fi
    elif command -v "$tool" >/dev/null 2>&1; then continue; fi
    case $tool in
      python3) formula=python ;;
      mise) formula=mise ;;
      codex) formula=codex ;;
      claude) formula=claude-code ;;
    esac
    confirm "Install missing $tool via Homebrew ($formula)?" || die "Install $tool yourself and rerun."
    case $tool in codex|claude) brew install --cask "$formula" ;; *) brew install "$formula" ;; esac
  done
  find_python || die 'Python 3.10+ is required.'
  for tool in mise codex claude curl lsof launchctl plutil shasum; do command -v "$tool" >/dev/null 2>&1 || die "Missing $tool in PATH."; done
  helper verify-package "$HERE"
  info "Claude Code: $(claude --version)"
  info "Codex: $(codex --version)"
}
private_run() { # secret-capable binary; return code only, never arbitrary output
  "$@" > "$ROOT/logs/setup-command.txt" 2>&1 || {
    printf 'Command failed; private diagnostic file: %s\n' "$ROOT/logs/setup-command.txt" >&2
    return 1
  }
}
import_account() {
  local subscription=$1 mode auth_path loginhome
  info "--- $subscription: choose the correct account in the browser. Pro and Enterprise must be distinct."
  ask mode 'Use browser login or import a dedicated auth file? (login/import)' login
  case $mode in
    login)
      loginhome="$ROOT/auth/$subscription"
      mkdir -m 700 "$loginhome"
      info "Dedicated CODEX_HOME: $loginhome"
      info 'Complete the browser login. Do not run normal Codex tasks from this dedicated home afterward.'
      CODEX_HOME="$loginhome" codex login
      auth_path="$loginhome/auth.json"
      ;;
    import)
      ask auth_path 'Absolute path of a dedicated, freshly authenticated auth.json on THIS Mac' ''
      [ -n "$auth_path" ] || die 'Auth-file path is required.'
      confirm 'This login is NOT shared with another laptop/proxy or your normal Codex CLI refresh chain?' || die 'Create a separate login first.'
      ;;
    *) die 'Choose login or import.' ;;
  esac
  [ -f "$auth_path" ] && [ ! -L "$auth_path" ] || die 'Auth input must be a regular file, not a symlink.'
  private_run env DATA_DIR="$ROOT/data" CONFIG_PATH="$ROOT/config.yaml" "$ROOT/bin/codex-proxy" auth import --subscription "$subscription" --auth-file "$auth_path" || die "$subscription import failed. Correct the login and follow partial-install recovery in RUNBOOK.md."
  info "$subscription credential imported into the private encrypted store."
}
make_control() {
  cat > "$ROOT/gatewayctl" <<'CONTROL'
#!/bin/bash
set -euo pipefail
set +x
umask 077
ROOT=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd -P)
# This wrapper owns exactly one installation. Ignore unrelated shell overrides.
unset CODEX_PROXY_LABEL CODEX_PROXY_PORT CODEX_PROXY_DATA_DIR CODEX_PROXY_CONFIG CODEX_PROXY_BIN CODEX_PROXY_LOG_DIR
export CODEX_PROXY_STATE_DIR="$ROOT" CODEX_PROXY_LABEL=local.codex-proxy.gateway
[ $# -gt 0 ] || set -- status
case $1 in
  configure-claude) exec /bin/bash "$ROOT/setup/setup.sh" --configure "$ROOT" ;;
  rollback-settings) exec /bin/bash "$ROOT/setup/setup.sh" --rollback-settings "$ROOT" ;;
  models) exec /bin/bash "$ROOT/setup/setup.sh" --models "$ROOT" ;;
  version) exec /bin/bash "$ROOT/setup/setup.sh" --version "$ROOT" ;;
  recover) shift; exec /bin/bash "$ROOT/source/scripts/proxyctl.sh" start "$@" ;;
  *) exec /bin/bash "$ROOT/source/scripts/proxyctl.sh" "$@" ;;
esac
CONTROL
  chmod 700 "$ROOT/gatewayctl"
}
configure_interactive() {
  ROOT=$1
  find_python || die 'Python 3.10+ is required.'
  helper health "$ROOT"
  [ ! -e "$ROOT/configure-backup.txt" ] || die 'A settings transaction already exists. Use rollback-settings or inspect its backup; do not apply twice.'
  info 'Claude Code must be signed into your Claude subscription separately (claude auth login).'
  if ! claude auth status >/dev/null 2>&1; then
    die 'Claude is not logged in. Run claude auth login, close its sessions, then rerun gatewayctl configure-claude.'
  fi
  info 'This will merge gateway env entries and a local plugin loader into ~/.claude/settings.json.'
  info 'It will append only the routing policy to ~/.claude/CLAUDE.md, preserving other instructions.'
  info 'It will NOT change your default model, context-window choices, hooks, permissions, or other plugins.'
  info 'Conflicting ANTHROPIC_API_KEY/AUTH_TOKEN/MODEL/DEFAULT_MODEL settings entries will be removed with your confirmation.'
  info 'Custom Authorization/x-api-key headers or an existing routing policy require manual resolution.'
  info 'Close ALL Claude Code sessions, Claude.app, IDE Claude sessions, and settings editors on THIS Mac.'
  confirm 'Have you closed them and do you authorize this settings merge, including removing conflicting auth/model env overrides?' || { info 'Settings unchanged. Later: gatewayctl configure-claude'; return; }
  for var in ANTHROPIC_API_KEY ANTHROPIC_AUTH_TOKEN ANTHROPIC_MODEL ANTHROPIC_DEFAULT_MODEL; do
    if [ -n "${!var:-}" ]; then die "$var is exported in this terminal. Remove it from the shell/profile and rerun; settings remain unchanged."; fi
  done
  helper configure "$ROOT" --remove-overrides
  info 'Configuration complete. Open a NEW Claude Code session and run /agent-routing status.'
  info "Terminal recovery (does not require Claude): $ROOT/gatewayctl recover"
  info "Offline settings rollback: $ROOT/gatewayctl rollback-settings"
}
install_fresh() {
  [ -t 0 ] || die 'Interactive installation needs a terminal. Use --check for a noninteractive preflight.'
  ensure_dependencies
  info 'Fresh dual-account gateway + GPT-first agent router. No existing services will be stopped.'
  ask ROOT 'Install root (canonical absolute path, no spaces or colons)' "$HOME/.codex-proxy"
  ask PORT 'Loopback port' 10001
  ask KEY_USER 'Local key owner label (not an email or password)' "$(id -un)"
  ask KEY_DEVICE 'Device label (letters/digits/dots/hyphens)' mac-laptop
  ask CLIENT_VERSION 'Declared Codex compatibility version (tested: 0.164.0)' 0.164.0
  info 'The compatibility version changes the model catalog requested from the backend; it is not this gateway version.'
  confirm 'Proceed with a fresh local installation and two dedicated account logins?' || die 'Cancelled before installation.'
  helper init "$ROOT" --port "$PORT" --user "$KEY_USER" --device "$KEY_DEVICE" --version "$CLIENT_VERSION"
  info "Preparing source in $ROOT/source"
  cp -R "$HERE/payload/gateway" "$ROOT/source"
  mkdir -m 700 "$ROOT/setup" "$ROOT/setup/lib" "$ROOT/setup/payload"
  cp "$HERE/setup.sh" "$ROOT/setup/setup.sh"
  cp "$HERE/lib/"*.py "$HERE/lib/"*.sh "$ROOT/setup/lib/"
  cp "$HERE/payload/routing-policy.md" "$ROOT/setup/payload/"
  cp "$HERE/SOURCE-PROVENANCE.json" "$ROOT/setup/"
  cp -R "$HERE/payload/agent-model-router" "$ROOT/plugins/agent-model-router"
  helper config "$ROOT"
  info 'Installing pinned Go toolchain 1.25.14 and building from the bundled source (network downloads may occur).'
  mise install go@1.25.14
  (cd "$ROOT/source" && mise exec go@1.25.14 -- go build -trimpath -o bin/codex-proxy ./cmd/codex-proxy && mise exec go@1.25.14 -- go build -trimpath -o bin/claude-settings-preimage ./cmd/claude-settings-preimage)
  cp "$ROOT/source/bin/codex-proxy" "$ROOT/bin/codex-proxy"
  cp "$ROOT/source/bin/claude-settings-preimage" "$ROOT/bin/claude-settings-preimage"
  chmod 700 "$ROOT/bin/"*
  make_control
  # This is a declared hooks-module API, not a guessed model override.
  private_run claude plugin validate "$ROOT/plugins/agent-model-router" || die 'Router plugin validation failed. Do not enable it on this Claude build.'
  if grep -Eq 'error TS[0-9]+|hooks module did not load' "$ROOT/logs/setup-command.txt"; then die 'Router API/type validation failed; setup stopped before login/settings edits.'; fi
  private_run claude plugin test "$ROOT/plugins/agent-model-router" || die 'Router tests failed on this Claude build; do not enable it.'
  import_account pro
  import_account enterprise
  info 'Issuing a laptop-specific client key; value is never printed.'
  env DATA_DIR="$ROOT/data" CONFIG_PATH="$ROOT/config.yaml" "$ROOT/bin/codex-proxy" keys issue --user "$KEY_USER" --device "$KEY_DEVICE" --application claude-code --label mac-setup > "$ROOT/client-key.txt"
  chmod 600 "$ROOT/client-key.txt"
  helper key-check "$ROOT"
  if launchctl print "gui/$(id -u)/local.codex-proxy.gateway" >/dev/null 2>&1 || [ -e "$HOME/Library/LaunchAgents/local.codex-proxy.gateway.plist" ]; then
    die 'A gateway service appeared during setup; refusing to replace it.'
  fi
  info 'Installing login service. Credentials are imported; Claude settings are still unchanged.'
  CODEX_PROXY_LABEL=local.codex-proxy.gateway CODEX_PROXY_STATE_DIR="$ROOT" CODEX_PROXY_DATA_DIR="$ROOT/data" CODEX_PROXY_CONFIG="$ROOT/config.yaml" CODEX_PROXY_BIN="$ROOT/bin/codex-proxy" CODEX_PROXY_LOG_DIR="$ROOT/logs" CODEX_PROXY_PORT="$PORT" NO_BUILD=1 /bin/bash "$ROOT/source/scripts/proxyctl.sh" install
  helper health "$ROOT"
  info "Gateway is serving. Operator command: $ROOT/gatewayctl"
  configure_interactive "$ROOT"
}
main() {
  case $1 in
    --check) check_only ;;
    --version) find_python || die 'Python 3.10+ required.'; helper version "$2" ;;
    --models) require_platform; find_python || die 'Python 3.10+ required.'; helper models "$2" ;;
    --install) install_fresh ;;
    --configure) require_platform; configure_interactive "$2" ;;
    --rollback-settings)
      require_platform; find_python || die 'Python 3.10+ required.'
      info 'Close ALL Claude Code sessions and editors. Newer settings edits are never overwritten.'
      confirm 'Restore the original settings/instructions from this installer transaction?' || die 'Cancelled.'
      helper restore "$2"; info 'Rollback complete. Gateway left running deliberately; stop it only after Claude is disconnected.' ;;
  esac
}

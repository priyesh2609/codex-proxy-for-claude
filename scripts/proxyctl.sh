#!/bin/bash
# proxyctl.sh - run and operate the codex-proxy gateway as a per-user macOS
# login service (a launchd LaunchAgent). The Makefile targets call this script;
# run it with no arguments for the command list.
#
# Settings, highest precedence first:
#   1. CODEX_PROXY_* environment variables (the Makefile forwards PORT=,
#      DATA_DIR=, CONFIG_PATH=, BIN_PATH=, LOG_DIR= and LABEL= given on the
#      make command line). A bare PORT or DATA_DIR in your shell is ignored on
#      purpose, so an unrelated dev server's PORT can never move the gateway.
#   2. Values saved by the last `service-install` in $STATE_DIR/proxyctl.env.
#   3. Defaults below.
#
# Nothing here edits Claude Code settings, ~/.codex, or any credential file.
set -euo pipefail
umask 077

SELF=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd -P)
REPO=$(cd "$SELF/.." && pwd -P)
DOMAIN="gui/$(id -u)"
STATE_DIR=${CODEX_PROXY_STATE_DIR:-$HOME/.codex-proxy}
ENV_FILE=$STATE_DIR/proxyctl.env
TS=$(date +%Y%m%d-%H%M%S)

info() { printf '%s\n' "$*"; }
warn() { printf 'warn: %s\n' "$*" >&2; }
die() { printf 'error: %s\n' "$*" >&2; exit 1; }

# ---------------------------------------------------------------- settings

valid_value() { # name value
	local re
	case $1 in
	LABEL) re='^[A-Za-z0-9._-]+$' ;;
	PORT) re='^[0-9]+$' ;;
	*) re='^/[A-Za-z0-9_./+@,:=~-]+$' ;;
	esac
	[[ $2 =~ $re ]] || return 1
	if [ "$1" = PORT ]; then [ "$2" -ge 1 ] && [ "$2" -le 65535 ]; fi
}

load_settings() {
	LABEL=local.codex-proxy.gateway
	PORT=10001
	DATA_DIR=$STATE_DIR/data
	CONFIG_PATH=$STATE_DIR/config.yaml
	BIN_PATH=$STATE_DIR/bin/codex-proxy
	LOG_DIR=$HOME/Library/Logs/codex-proxy
	if [ -f "$ENV_FILE" ]; then
		local k v
		while IFS='=' read -r k v; do
			case $k in
			LABEL | PORT | DATA_DIR | CONFIG_PATH | BIN_PATH | LOG_DIR) eval "$k=\$v" ;;
			esac
		done <"$ENV_FILE"
	fi
	[ -z "${CODEX_PROXY_LABEL:-}" ] || LABEL=$CODEX_PROXY_LABEL
	[ -z "${CODEX_PROXY_PORT:-}" ] || PORT=$CODEX_PROXY_PORT
	[ -z "${CODEX_PROXY_DATA_DIR:-}" ] || DATA_DIR=$CODEX_PROXY_DATA_DIR
	[ -z "${CODEX_PROXY_CONFIG:-}" ] || CONFIG_PATH=$CODEX_PROXY_CONFIG
	[ -z "${CODEX_PROXY_BIN:-}" ] || BIN_PATH=$CODEX_PROXY_BIN
	[ -z "${CODEX_PROXY_LOG_DIR:-}" ] || LOG_DIR=$CODEX_PROXY_LOG_DIR
	local name
	for name in LABEL PORT DATA_DIR CONFIG_PATH BIN_PATH LOG_DIR; do
		eval "v=\$$name"
		valid_value "$name" "$v" || die "invalid $name '$v' (paths must be absolute, without spaces or shell characters)"
	done
	case $STATE_DIR in /*) ;; *) die "CODEX_PROXY_STATE_DIR must be absolute" ;; esac
	PLIST=$HOME/Library/LaunchAgents/$LABEL.plist
	BACKUP_DIR=$STATE_DIR/backups
	OUT_LOG=$LOG_DIR/gateway.out.log
	ERR_LOG=$LOG_DIR/gateway.err.log
}

save_settings() {
	mkdir -p "$STATE_DIR"
	chmod 700 "$STATE_DIR"
	{
		printf 'LABEL=%s\nPORT=%s\nDATA_DIR=%s\nCONFIG_PATH=%s\nBIN_PATH=%s\nLOG_DIR=%s\n' \
			"$LABEL" "$PORT" "$DATA_DIR" "$CONFIG_PATH" "$BIN_PATH" "$LOG_DIR"
	} >"$ENV_FILE.tmp"
	chmod 600 "$ENV_FILE.tmp"
	mv "$ENV_FILE.tmp" "$ENV_FILE"
}

# ----------------------------------------------------------------- helpers

is_loaded() { launchctl print "$DOMAIN/$LABEL" >/dev/null 2>&1; }
svc_field() { launchctl print "$DOMAIN/$LABEL" 2>/dev/null | awk -v key="$1" '$0 ~ "^[[:space:]]*" key " = " { sub(/^[^=]*= /, ""); print; exit }'; }
svc_pid() { svc_field pid; }
listener_pids() { lsof -nP -iTCP:"$PORT" -sTCP:LISTEN -t 2>/dev/null | sort -u || true; }
http_code() { curl -s -m 3 -o /dev/null -w '%{http_code}' "http://127.0.0.1:$PORT$1" 2>/dev/null || true; }

autostart_state() {
	local line
	line=$(launchctl print-disabled "$DOMAIN" 2>/dev/null | grep -F "\"$LABEL\"" || true)
	case $line in
	*disabled*) echo disabled ;;
	*) echo enabled ;;
	esac
}

wait_http() { # path seconds
	local i=0
	while [ "$i" -lt "${2:-30}" ]; do
		[ "$(http_code "$1")" = 200 ] && return 0
		sleep 1
		i=$((i + 1))
	done
	return 1
}

wait_stopped() {
	local i=0
	while [ "$i" -lt 45 ]; do
		if ! is_loaded && [ -z "$(listener_pids)" ]; then return 0; fi
		sleep 1
		i=$((i + 1))
	done
	return 1
}

need_bin() {
	if [ ! -x "$BIN_PATH" ]; then
		if [ -x "$REPO/bin/codex-proxy" ] && [ ! -f "$PLIST" ]; then
			BIN_PATH=$REPO/bin/codex-proxy
			warn "no installed binary; using $BIN_PATH"
		else
			die "no binary at $BIN_PATH (run: make service-install)"
		fi
	fi
}

port_conflict_check() {
	local pids pid
	pids=$(listener_pids)
	[ -z "$pids" ] && return 0
	pid=$(svc_pid || true)
	for p in $pids; do
		if [ -n "$pid" ] && [ "$p" = "$pid" ]; then continue; fi
		warn "port $PORT is already in use by:"
		ps -p "$p" -o pid=,etime=,command= 2>/dev/null | cut -c1-140 >&2 || true
		die "stop that process first (kill -TERM $p) or pick another port (make ... PORT=<n>)"
	done
}

canon_check() { # a directory that exists must already be canonical (no symlinks)
	local p=$1 real
	[ -d "$p" ] || return 0
	real=$(cd "$p" && pwd -P)
	[ "$real" = "$p" ] || die "$p contains a symlink; use the canonical path $real (data backup and restore refuse symlinks)"
}

rotate_logs() {
	local f i
	for f in "$OUT_LOG" "$ERR_LOG"; do
		[ -f "$f" ] || continue
		[ "$(stat -f %z "$f")" -gt 10485760 ] || continue
		i=2
		while [ "$i" -ge 1 ]; do
			[ -f "$f.$i" ] && mv "$f.$i" "$f.$((i + 1))"
			i=$((i - 1))
		done
		mv "$f" "$f.1"
	done
}

# ------------------------------------------------------------------- build

cmd_build() {
	cd "$REPO"
	# Build beside the target and rename into place. Never write the target in
	# place: macOS kills a running binary whose file changes under it (SIGKILL,
	# Code Signature Invalid), and a rename gives the new file a new inode.
	${MISE:-mise} exec -- go build -trimpath -o bin/codex-proxy.new ./cmd/codex-proxy
	mv bin/codex-proxy.new bin/codex-proxy
	info "built $REPO/bin/codex-proxy ($(shasum -a 256 bin/codex-proxy | cut -c1-12))"
}

install_binary() {
	local src=$REPO/bin/codex-proxy
	[ -x "$src" ] || die "no built binary at $src (run: make build)"
	mkdir -p "$(dirname "$BIN_PATH")"
	chmod 700 "$(dirname "$BIN_PATH")"
	if [ -f "$BIN_PATH" ]; then cp -p "$BIN_PATH" "$BIN_PATH.prev"; fi
	cp "$src" "$BIN_PATH.new"
	chmod 755 "$BIN_PATH.new"
	mv "$BIN_PATH.new" "$BIN_PATH"
}

# ----------------------------------------------------------------- service

xml_escape() { sed -e 's/&/\&amp;/g' -e 's/</\&lt;/g' -e 's/>/\&gt;/g'; }

write_plist() {
	local d=$HOME/Library/LaunchAgents
	mkdir -p "$d"
	{
		cat <<EOF
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>Label</key>
	<string>$(printf '%s' "$LABEL" | xml_escape)</string>
	<key>ProgramArguments</key>
	<array>
		<string>$(printf '%s' "$BIN_PATH" | xml_escape)</string>
		<string>serve</string>
	</array>
	<key>EnvironmentVariables</key>
	<dict>
		<key>PORT</key>
		<string>$PORT</string>
		<key>DATA_DIR</key>
		<string>$(printf '%s' "$DATA_DIR" | xml_escape)</string>
		<key>CONFIG_PATH</key>
		<string>$(printf '%s' "$CONFIG_PATH" | xml_escape)</string>
		<key>PATH</key>
		<string>/usr/bin:/bin:/usr/sbin:/sbin</string>
	</dict>
	<key>WorkingDirectory</key>
	<string>$(printf '%s' "$STATE_DIR" | xml_escape)</string>
	<key>RunAtLoad</key>
	<true/>
	<key>KeepAlive</key>
	<dict>
		<key>SuccessfulExit</key>
		<false/>
	</dict>
	<key>ThrottleInterval</key>
	<integer>10</integer>
	<key>ExitTimeOut</key>
	<integer>30</integer>
	<key>StandardOutPath</key>
	<string>$(printf '%s' "$OUT_LOG" | xml_escape)</string>
	<key>StandardErrorPath</key>
	<string>$(printf '%s' "$ERR_LOG" | xml_escape)</string>
</dict>
</plist>
EOF
	} >"$PLIST.tmp"
	plutil -lint "$PLIST.tmp" >/dev/null || die "generated plist is invalid"
	chmod 644 "$PLIST.tmp"
	mv "$PLIST.tmp" "$PLIST"
}

backup_into() { # name
	need_bin
	mkdir -p "$BACKUP_DIR"
	chmod 700 "$BACKUP_DIR"
	local out=$BACKUP_DIR/$1-$TS
	DATA_DIR=$DATA_DIR CONFIG_PATH=$CONFIG_PATH "$BIN_PATH" data backup --data-dir "$DATA_DIR" --output "$out" >/dev/null ||
		die "data backup failed (see the exit code table in docs/OPERATIONS.md); nothing was changed"
	info "backup: $out"
}

cmd_install() {
	command -v launchctl >/dev/null || die "launchctl not found (macOS only)"
	canon_check "$STATE_DIR"
	canon_check "$DATA_DIR"
	[ -n "${NO_BUILD:-}" ] || cmd_build
	[ -f "$CONFIG_PATH" ] || {
		[ -f "$REPO/config.yaml" ] || die "no config at $CONFIG_PATH and no $REPO/config.yaml to seed it from"
		mkdir -p "$(dirname "$CONFIG_PATH")"
		cp "$REPO/config.yaml" "$CONFIG_PATH"
		chmod 600 "$CONFIG_PATH"
		info "seeded $CONFIG_PATH from $REPO/config.yaml (edit it there, then: make restart)"
	}
	if is_loaded; then
		info "service already loaded; replacing it"
		launchctl bootout "$DOMAIN/$LABEL" 2>/dev/null || true
		wait_stopped || die "the running service did not stop within 45s"
	fi
	port_conflict_check
	mkdir -p "$STATE_DIR" "$LOG_DIR" "$(dirname "$DATA_DIR")"
	chmod 700 "$STATE_DIR" "$LOG_DIR"
	[ -d "$DATA_DIR" ] || { mkdir -m 700 "$DATA_DIR"; info "created empty data dir $DATA_DIR (import credentials next: make reauth)"; }
	if [ -f "$DATA_DIR/codex-proxy.db" ] && [ -z "${SKIP_BACKUP:-}" ]; then
		# The new binary may migrate the database (schema 12 is forward-only), so
		# the first thing it does to existing data is a verified backup. The
		# command refuses if any other process still holds the files open.
		install_binary
		backup_into pre-install
	else
		install_binary
	fi
	save_settings
	rotate_logs
	write_plist
	launchctl enable "$DOMAIN/$LABEL" 2>/dev/null || true
	launchctl bootstrap "$DOMAIN" "$PLIST" || die "launchctl bootstrap failed"
	info "loaded $LABEL; it will also start at every login"
	if wait_http /health 30; then
		info "serving on http://127.0.0.1:$PORT (health 200, ready $(http_code /ready))"
		[ "$(http_code /ready)" = 200 ] || warn "/ready is not 200: a local dependency failed (curl http://127.0.0.1:$PORT/ready shows which; make doctor)"
		info "Codex logins: make status (import one with: make reauth SUBSCRIPTION=pro AUTH_FILE=<file>)"
	else
		warn "no health answer within 30s; last log lines:"
		tail -n 15 "$ERR_LOG" "$OUT_LOG" 2>/dev/null | cut -c1-200 >&2 || true
		exit 1
	fi
}

cmd_uninstall() {
	if is_loaded; then
		launchctl bootout "$DOMAIN/$LABEL" 2>/dev/null || true
		wait_stopped || warn "service still shutting down after 45s"
	fi
	rm -f "$PLIST"
	info "removed $PLIST (kept: $DATA_DIR, $CONFIG_PATH, $BIN_PATH, logs in $LOG_DIR, backups in $BACKUP_DIR)"
}

cmd_start() {
	[ -f "$PLIST" ] || die "not installed (run: make service-install)"
	if is_loaded; then
		# Loaded but not running: it exited cleanly (for example a plain SIGTERM),
		# which KeepAlive treats as intentional, so start it explicitly.
		if [ -z "$(svc_pid || true)" ]; then
			port_conflict_check
			launchctl kickstart "$DOMAIN/$LABEL" || die "launchctl kickstart failed"
		else info "already running"; fi
	else
		port_conflict_check
		rotate_logs
		launchctl enable "$DOMAIN/$LABEL" 2>/dev/null || true
		launchctl bootstrap "$DOMAIN" "$PLIST" || die "launchctl bootstrap failed"
	fi
	wait_http /health 30 && info "up on port $PORT (ready $(http_code /ready))" || die "no health answer within 30s (make logs)"
}

cmd_stop() {
	if is_loaded; then
		launchctl bootout "$DOMAIN/$LABEL" 2>/dev/null || true
		wait_stopped && info "stopped (it starts again at next login unless: make service-disable)" || die "still running after 45s"
	else
		info "not running"
	fi
}

cmd_restart() { cmd_stop; cmd_start; }

cmd_enable() { launchctl enable "$DOMAIN/$LABEL"; info "start at login: enabled"; }
cmd_disable() { launchctl disable "$DOMAIN/$LABEL"; info "start at login: disabled (the plist stays; this session is unchanged)"; }

cmd_status() {
	local pid ready
	pid=$(svc_pid || true)
	info "label:        $LABEL"
	info "service:      $(is_loaded && echo "loaded, state $(svc_field state), pid ${pid:--}, last exit $(svc_field 'last exit code')" || echo 'not loaded')"
	info "at login:     $([ -f "$PLIST" ] && autostart_state || echo 'not installed')"
	ready=$(http_code /ready)
	info "port:         $PORT (listener pids: $(listener_pids | tr '\n' ' '))"
	info "health/ready: $(http_code /health) / $ready"
	info "binary:       $BIN_PATH $([ -x "$BIN_PATH" ] && echo "($(shasum -a 256 "$BIN_PATH" | cut -c1-12), $(stat -f %Sm -t '%Y-%m-%d %H:%M' "$BIN_PATH"))" || echo '(missing)')"
	info "data dir:     $DATA_DIR"
	info "config:       $CONFIG_PATH"
	info "logs:         $LOG_DIR"
	if [ "$ready" = 200 ] && [ -x "$BIN_PATH" ]; then
		info "--- providers"
		PORT=$PORT "$BIN_PATH" subscriptions health 2>&1 | head -12 | cut -c1-160 || true
	fi
}

cmd_logs() {
	[ -f "$OUT_LOG" ] || [ -f "$ERR_LOG" ] || die "no logs yet in $LOG_DIR"
	if [ -n "${FOLLOW:-}" ]; then
		exec tail -n "${LINES_N:-30}" -F "$OUT_LOG" "$ERR_LOG"
	fi
	local f
	for f in "$ERR_LOG" "$OUT_LOG"; do
		[ -f "$f" ] || continue
		printf '=== %s (last %s lines)\n' "$f" "${LINES_N:-60}"
		tail -n "${LINES_N:-60}" "$f" | cut -c1-400
	done
}

# ------------------------------------------------------------- operations

cmd_backup() {
	need_bin
	local was=0 rc=0
	if is_loaded; then was=1; cmd_stop >/dev/null; fi
	(backup_into manual) || rc=$?
	[ "$was" = 0 ] || cmd_start >/dev/null
	return "$rc"
}

cmd_restore() {
	need_bin
	local b=${BACKUP:-}
	[ -n "$b" ] || die "BACKUP=<absolute backup dir> is required (see: ls $BACKUP_DIR)"
	[ -d "$b" ] || die "no such backup directory: $b"
	[ "${CONFIRM:-}" = 1 ] || die "this replaces the data dir (the current one is moved aside, not deleted); repeat with CONFIRM=1"
	local was=0 moved=$DATA_DIR.replaced-$TS
	if is_loaded; then was=1; cmd_stop >/dev/null; fi
	[ ! -d "$DATA_DIR" ] || mv "$DATA_DIR" "$moved"
	if "$BIN_PATH" data restore --backup "$b" --data-dir "$DATA_DIR" >/dev/null; then
		info "restored $b -> $DATA_DIR (previous data kept at $moved)"
	else
		rmdir "$DATA_DIR" 2>/dev/null || true
		[ ! -d "$moved" ] || mv "$moved" "$DATA_DIR"
		[ "$was" = 0 ] || cmd_start >/dev/null || true
		die "restore failed; the original data dir is back in place"
	fi
	[ "$was" = 0 ] || cmd_start
}

cmd_upgrade() {
	[ -f "$PLIST" ] || die "not installed (run: make service-install)"
	cmd_build
	if [ -z "${FORCE:-}" ] && [ -x "$BIN_PATH" ] && cmp -s "$REPO/bin/codex-proxy" "$BIN_PATH"; then
		info "installed binary is already the current build (FORCE=1 to redo)"
		return 0
	fi
	local was=0
	if is_loaded; then was=1; cmd_stop >/dev/null; fi
	if [ -f "$DATA_DIR/codex-proxy.db" ]; then
		(backup_into pre-upgrade) || { [ "$was" = 0 ] || cmd_start >/dev/null || true; die "upgrade aborted before changing anything; the previous service state was restored"; }
	fi
	install_binary
	rotate_logs
	cmd_start || {
		warn "the new binary did not come up; the previous binary is $BIN_PATH.prev"
		warn "if a schema migration already ran, do not start an older binary on this data dir:"
		warn "restore the pre-upgrade backup first: make restore BACKUP=<dir above> CONFIRM=1"
		exit 1
	}
}

cmd_cli() {
	need_bin
	DATA_DIR=$DATA_DIR CONFIG_PATH=$CONFIG_PATH PORT=$PORT exec "$BIN_PATH" "$@"
}

cmd_reauth() {
	local sub=${SUBSCRIPTION:-} file=${AUTH_FILE:-}
	[ -n "$sub" ] && [ -n "$file" ] || die "SUBSCRIPTION=pro AUTH_FILE=<path> are required"
	case $sub in pro | enterprise) ;; *) die "SUBSCRIPTION must be pro or enterprise" ;; esac
	[ -f "$file" ] || die "no such file: $file"
	need_bin
	local was=0 rc=0
	if is_loaded; then was=1; cmd_stop >/dev/null; fi
	DATA_DIR=$DATA_DIR CONFIG_PATH=$CONFIG_PATH "$BIN_PATH" auth import --subscription "$sub" --auth-file "$file" || rc=$?
	[ "$was" = 0 ] || cmd_start >/dev/null
	return "$rc"
}

client_key() {
	if [ -n "${CODEX_PROXY_CLIENT_KEY:-}" ]; then printf '%s' "$CODEX_PROXY_CLIENT_KEY"; return; fi
	[ -t 0 ] || die "set CODEX_PROXY_CLIENT_KEY or run from a terminal"
	local k
	read -r -s -p 'codex-proxy client key (input hidden): ' k >&2
	echo >&2
	printf '%s' "$k"
}

cmd_models() {
	[ "$(http_code /ready)" != 000 ] || die "gateway is not answering on port $PORT (make start)"
	local key body
	key=$(client_key)
	# The key goes in on stdin, never in argv, so it cannot show up in ps.
	body=$(printf 'X-Codex-Proxy-Key: %s\n' "$key" | curl -s -m 30 -H @- "http://127.0.0.1:$PORT/anthropic/v1/models?limit=1000") || die "request failed"
	printf '%s' "$body" | python3 -I -c '
import json, os, sys
try:
    data = json.load(sys.stdin)["data"]
except Exception:
    sys.exit("error: unexpected reply (wrong key, or gateway not ready?)")
show_all = bool(os.environ.get("MODELS_ALL"))
rows = [m for m in data if show_all or m["id"].startswith("gpt-")]
width = max([len(m["id"]) for m in rows] + [10])
print("%-*s  %8s  %s" % (width, "model id", "window", "name"))
for m in sorted(rows, key=lambda m: m["id"]):
    print("%-*s  %8s  %s" % (width, m["id"], m.get("max_input_tokens", ""), m.get("display_name", "")))
print("\n%d model ids (MODELS_ALL=1 includes native Claude models)" % len(rows))
'
}

cmd_claude_config() {
	cat <<EOF
Claude Code needs exactly these three entries in its settings 'env' (or exported
in the shell that starts it) to use this gateway. ANTHROPIC_API_KEY and
ANTHROPIC_AUTH_TOKEN must stay unset.

  ANTHROPIC_BASE_URL                           = http://127.0.0.1:$PORT/anthropic
  ANTHROPIC_CUSTOM_HEADERS                     = X-Codex-Proxy-Key: <your client key>
  CLAUDE_CODE_ENABLE_GATEWAY_MODEL_DISCOVERY   = 1

Issue a key:      make keys-issue KEY_USER=<you> KEY_DEVICE=<this-mac>
Check this setup: make doctor
The permanent settings edit is the manual procedure in docs/OPERATIONS.md.
EOF
}

# ------------------------------------------------------------------ doctor

PROBLEMS=0
ok() { printf '  ok    %s\n' "$*"; }
bad() { printf '  FAIL  %s\n' "$*"; PROBLEMS=$((PROBLEMS + 1)); }
note() { printf '  warn  %s\n' "$*"; }

cmd_doctor() {
	info "codex-proxy doctor ($LABEL, port $PORT)"
	if [ -x "$BIN_PATH" ]; then ok "binary $BIN_PATH"; else bad "binary missing: $BIN_PATH (make service-install)"; fi
	if [ -f "$PLIST" ]; then
		plutil -lint "$PLIST" >/dev/null 2>&1 && ok "launch agent plist is valid" || bad "plist does not lint: $PLIST"
		[ "$(autostart_state)" = enabled ] && ok "starts at login" || note "start at login is disabled (make service-enable)"
	else bad "launch agent not installed (make service-install)"; fi
	if is_loaded; then ok "service loaded (pid $(svc_pid || echo -), last exit $(svc_field 'last exit code'))"; else bad "service not loaded (make start)"; fi
	local h r
	h=$(http_code /health)
	r=$(http_code /ready)
	[ "$h" = 200 ] && ok "health 200" || bad "health $h"
	[ "$r" = 200 ] && ok "ready 200" || bad "ready $r (a local dependency failed; curl http://127.0.0.1:$PORT/ready names it)"
	if [ "$h" = 200 ] && [ -x "$BIN_PATH" ]; then
		local name st
		while read -r name st; do
			case $st in
			ok) ok "Codex login $name: ok" ;;
			needs-reauth) bad "Codex login $name needs a new login (make reauth SUBSCRIPTION=$name AUTH_FILE=<file>)" ;;
			*) note "Codex login $name: $st (native Claude traffic is unaffected)" ;;
			esac
		done < <(PORT=$PORT "$BIN_PATH" subscriptions health 2>/dev/null | awk -F'\t' '$2 ~ /^(ok|pending|needs-reauth|unknown)$/ {print $1, $2}')
	fi
	if [ -d "$DATA_DIR" ]; then
		[ "$(stat -f %Lp "$DATA_DIR")" = 700 ] && ok "data dir mode 700" || bad "data dir mode is $(stat -f %Lp "$DATA_DIR"), the gateway requires 700"
	else bad "data dir missing: $DATA_DIR"; fi
	[ -f "$CONFIG_PATH" ] && ok "config $CONFIG_PATH" || bad "config missing: $CONFIG_PATH"
	local other
	other=$(listener_pids | grep -vx "$(svc_pid 2>/dev/null || echo none)" || true)
	[ -z "$other" ] || note "another process listens on $PORT: $(echo $other)"
	local f n hits=""
	for f in .zshenv .zprofile .zshrc .bash_profile .profile; do
		[ -f "$HOME/$f" ] || continue
		for n in $(grep -nE '^[[:space:]]*(export[[:space:]]+)?ANTHROPIC_(API_KEY|AUTH_TOKEN)=' "$HOME/$f" 2>/dev/null | cut -d: -f1 || true); do
			hits="$hits$f:$n "
		done
	done
	[ -z "$hits" ] && ok "no ANTHROPIC_API_KEY / ANTHROPIC_AUTH_TOKEN exported by shell startup files" || bad "shell startup files set an Anthropic auth override at: $hits(remove it; it bypasses your Claude login)"
	[ -z "${ANTHROPIC_API_KEY:-}${ANTHROPIC_AUTH_TOKEN:-}" ] && ok "no Anthropic auth override in this shell" || bad "this shell has ANTHROPIC_API_KEY or ANTHROPIC_AUTH_TOKEN set"
	local s=$HOME/.claude/settings.json
	if [ -f "$s" ] && command -v python3 >/dev/null; then
		python3 -I - "$s" "$PORT" <<'PY' || true
import json, os, sys
try:
    d = json.load(open(sys.argv[1]))
except Exception:
    print("  warn  could not read Claude Code settings"); sys.exit(0)
env = d.get("env", {}) if isinstance(d.get("env"), dict) else {}
url = env.get("ANTHROPIC_BASE_URL", "")
want = "http://127.0.0.1:%s/anthropic" % sys.argv[2]
print("  %s    Claude Code ANTHROPIC_BASE_URL %s" % ("ok  " if url == want else "warn", "points at this gateway" if url == want else "is %r, expected %s" % (url or "unset", want)))
print("  %s    Claude Code sends the client key header" % ("ok  " if "X-Codex-Proxy-Key" in env.get("ANTHROPIC_CUSTOM_HEADERS", "") else "warn"))
m = d.get("model", "")
if isinstance(m, str) and m.startswith("gpt-"):
    print("  warn  Claude Code default model is the Codex alias %s; a Claude Code started without the gateway cannot reach it (use /model default)" % m)
window = str(env.get("CLAUDE_CODE_MAX_CONTEXT_TOKENS") or os.environ.get("CLAUDE_CODE_MAX_CONTEXT_TOKENS") or "")
if window.isdigit() and int(window) > 0:
    print("  ok      Claude Code assumes a %s-token window for Codex aliases (CLAUDE_CODE_MAX_CONTEXT_TOKENS)" % window)
elif window:
    print("  warn  CLAUDE_CODE_MAX_CONTEXT_TOKENS is %r, not a token count; Claude Code will ignore it" % window[:20])
else:
    print("  warn  CLAUDE_CODE_MAX_CONTEXT_TOKENS is not set: Claude Code reports every Codex alias as isn't recognized, assumes a 1m window, and compacts far above the real 272K (set 272000; see the README)")
PY
	fi
	if [ "$PROBLEMS" = 0 ]; then info "all checks passed"; else info "$PROBLEMS problem(s)"; exit 1; fi
}

cmd_config() {
	cat <<EOF
LABEL=$LABEL
PORT=$PORT
DATA_DIR=$DATA_DIR
CONFIG_PATH=$CONFIG_PATH
BIN_PATH=$BIN_PATH
LOG_DIR=$LOG_DIR
STATE_DIR=$STATE_DIR
PLIST=$PLIST
saved settings: $([ -f "$ENV_FILE" ] && echo "$ENV_FILE" || echo none)
EOF
}

usage() {
	cat <<'EOF'
usage: proxyctl.sh <command>

service:  install uninstall start stop restart enable disable status logs doctor
data:     backup restore upgrade reauth
clients:  models claude-config
other:    build cli <codex-proxy args...> config

Every command is also a make target (make help).
EOF
}

main() {
	local cmd=${1:-}
	[ $# -eq 0 ] || shift
	load_settings
	case $cmd in
	install) cmd_install ;;
	uninstall) cmd_uninstall ;;
	start) cmd_start ;;
	stop) cmd_stop ;;
	restart) cmd_restart ;;
	enable) cmd_enable ;;
	disable) cmd_disable ;;
	status) cmd_status ;;
	logs) cmd_logs ;;
	doctor) cmd_doctor ;;
	backup) cmd_backup ;;
	restore) cmd_restore ;;
	upgrade) cmd_upgrade ;;
	reauth) cmd_reauth ;;
	models) cmd_models ;;
	claude-config) cmd_claude_config ;;
	build) cmd_build ;;
	cli) cmd_cli "$@" ;;
	config) cmd_config ;;
	help | -h | --help | "") usage ;;
	*) usage >&2; exit 2 ;;
	esac
}

main "$@"

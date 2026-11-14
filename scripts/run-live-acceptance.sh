#!/bin/bash
set -euo pipefail

# Isolated native + Pro gateway live acceptance wrapper (plan Task 17/19).
#
#   scripts/run-live-acceptance.sh capture --pro-auth-file <absolute-path>
#   scripts/run-live-acceptance.sh secret-scan --stage <stage> --repo <repo>
#
# capture is the ONLY command that performs paid inference, and only through
# the single literal pipeline below: the pre-built, verified, liveacceptance
# test binary running exactly TestGatewayLiveAcceptance, piped straight into
# the verified sanitizer. Nothing else here arms a run, reads the auth file,
# or talks to a provider. It never targets the operator's normal port, never
# names a non-Pro Codex route or the bare overflow alias, and never edits
# Claude or Codex settings. On success stdout is exactly the validated stage path;
# every other message is a fixed code on stderr. macOS only (/private/tmp,
# BSD stat); Go must be on PATH (for example an activated mise shell).

gateway_fail() {
  printf '%s\n' "run-live-acceptance: $1" >&2
  exit "${2:-1}"
}

gateway_usage() {
  gateway_fail invalid_grammar 2
}

gateway_stage_pattern='^/private/tmp/codex-proxy-live-evidence\.[A-Za-z0-9]{6}$'
gateway_exec_pattern='^/private/tmp/codex-proxy-live-exec\.[A-Za-z0-9]{6}$'
gateway_control_pattern='^\{"exec_stage":"(/private/tmp/codex-proxy-live-exec\.[A-Za-z0-9]{6})","scanner_device":(-?[0-9]+),"scanner_inode":([0-9]+),"scanner_sha256":"([0-9a-f]{64})","schema":"codex-proxy-gateway-live-control-v1"\}$'

# gateway_verify_binary <path>: an owner-only (0700) regular, single-link file
# owned by this user, never a symlink.
gateway_verify_binary() {
  local path="$1"
  [[ -f "$path" && ! -L "$path" ]] || return 1
  [[ "$(stat -f '%u %Lp %l' "$path")" == "$(id -u) 700 1" ]] || return 1
}

gateway_sha256() {
  shasum -a 256 "$1" | awk '{print $1}'
}

gateway_repo_check() {
  gateway_repo_root="$(pwd -P)"
  [[ "$PWD" == "$gateway_repo_root" ]] || gateway_fail not_repository_root
  [[ "$gateway_repo_root" == "$(git rev-parse --show-toplevel)" ]] || gateway_fail not_repository_root
  [[ "$(head -n 1 go.mod)" == "module codex-proxy-for-claude" ]] || gateway_fail not_repository_root
}

# gateway_scan <stage> <repo>: verify the retained scanner recorded in the
# stage control state, then run it directly with a closed environment.
gateway_scan() {
  local stage="$1" repo="$2" control scanner result
  [[ "$stage" =~ $gateway_stage_pattern ]] || gateway_fail invalid_grammar 2
  [[ "$repo" == "$gateway_repo_root" ]] || gateway_fail invalid_grammar 2
  [[ -d "$stage" && ! -L "$stage" ]] || gateway_fail stage_invalid
  [[ "$(stat -f '%u %Lp' "$stage")" == "$(id -u) 700" ]] || gateway_fail stage_invalid
  [[ -f "$stage/control.json" && ! -L "$stage/control.json" ]] || gateway_fail stage_invalid
  control="$(cat "$stage/control.json")"
  [[ "$control" =~ $gateway_control_pattern ]] || gateway_fail stage_invalid
  scanner="${BASH_REMATCH[1]}/secret-scan"
  [[ "${BASH_REMATCH[1]}" =~ $gateway_exec_pattern ]] || gateway_fail stage_invalid
  gateway_verify_binary "$scanner" || gateway_fail scanner_invalid
  [[ "$(stat -f '%d %i' "$scanner")" == "${BASH_REMATCH[2]} ${BASH_REMATCH[3]}" ]] || gateway_fail scanner_invalid
  [[ "$(gateway_sha256 "$scanner")" == "${BASH_REMATCH[4]}" ]] || gateway_fail scanner_invalid
  result="$(env -i GOTRACEBACK=none "$scanner" scan --repo "$repo" --stage "$stage" </dev/null 2>/dev/null)" || true
  [[ "$result" == clean ]] || gateway_fail "secret_scan_$result"
}

gateway_phase=init
gateway_live_stage_dir=''
gateway_exec_stage_dir=''
gateway_live_test_bin=''
gateway_sanitizer_bin=''
gateway_scanner_bin=''

# Phase-aware cleanup. The foreground pipeline is always reaped (bash waits
# for both the live test and the sanitizer) before this runs. Only a stage
# whose record, scans, and verification all passed is retained, together with
# its verified scanner, for Task 19; every earlier failure discards the stage
# and all three executables.
gateway_cleanup() {
  local status=$?
  trap - EXIT INT TERM HUP
  if [[ "$gateway_phase" != retained ]]; then
    if [[ -n "$gateway_exec_stage_dir" && "$gateway_exec_stage_dir" =~ $gateway_exec_pattern && -d "$gateway_exec_stage_dir" ]]; then
      rm -rf -- "$gateway_exec_stage_dir"
    fi
    if [[ -n "$gateway_live_stage_dir" && "$gateway_live_stage_dir" =~ $gateway_stage_pattern && -d "$gateway_live_stage_dir" ]]; then
      rm -rf -- "$gateway_live_stage_dir"
    fi
    [[ "$status" -ne 0 ]] || status=1
    printf '%s\n' "run-live-acceptance: discarded_$gateway_phase" >&2
  fi
  exit "$status"
}

gateway_capture() {
  local gateway_auth_file test_sha sanitizer_sha scanner_sha scanner_identity
  [[ $# -eq 2 && "$1" == --pro-auth-file ]] || gateway_usage
  gateway_auth_file="$2"
  [[ "$gateway_auth_file" == /* && "$gateway_auth_file" != *$'\n'* ]] || gateway_usage
  gateway_repo_check

  trap gateway_cleanup EXIT INT TERM HUP
  umask 077
  gateway_live_stage_dir="$(mktemp -d /private/tmp/codex-proxy-live-evidence.XXXXXX)"
  gateway_exec_stage_dir="$(mktemp -d /private/tmp/codex-proxy-live-exec.XXXXXX)"
  [[ "$gateway_live_stage_dir" =~ $gateway_stage_pattern && "$gateway_exec_stage_dir" =~ $gateway_exec_pattern ]] || gateway_fail stage_invalid
  chmod 700 "$gateway_live_stage_dir" "$gateway_exec_stage_dir"

  # Unarmed compile: no arming variable, auth path, or stage exists in any
  # compiler environment.
  gateway_phase=compile
  go test -c -tags=liveacceptance -trimpath -o "$gateway_exec_stage_dir/gateway-live.test" ./internal/acceptance </dev/null >/dev/null 2>&1 || gateway_fail compile_failed
  go build -trimpath -o "$gateway_exec_stage_dir/gateway-acceptance" ./cmd/gateway-acceptance </dev/null >/dev/null 2>&1 || gateway_fail compile_failed
  go build -trimpath -o "$gateway_exec_stage_dir/secret-scan" ./cmd/secret-scan </dev/null >/dev/null 2>&1 || gateway_fail compile_failed
  chmod 700 "$gateway_exec_stage_dir/gateway-live.test" "$gateway_exec_stage_dir/gateway-acceptance" "$gateway_exec_stage_dir/secret-scan"

  gateway_phase=verify_binaries
  gateway_verify_binary "$gateway_exec_stage_dir/gateway-live.test" || gateway_fail binary_invalid
  gateway_verify_binary "$gateway_exec_stage_dir/gateway-acceptance" || gateway_fail binary_invalid
  gateway_verify_binary "$gateway_exec_stage_dir/secret-scan" || gateway_fail binary_invalid
  gateway_live_test_bin="$gateway_exec_stage_dir/gateway-live.test"
  gateway_sanitizer_bin="$gateway_exec_stage_dir/gateway-acceptance"
  gateway_scanner_bin="$gateway_exec_stage_dir/secret-scan"
  test_sha="$(gateway_sha256 "$gateway_live_test_bin")"
  sanitizer_sha="$(gateway_sha256 "$gateway_sanitizer_bin")"
  scanner_sha="$(gateway_sha256 "$gateway_scanner_bin")"
  scanner_identity="$(stat -f '%d %i' "$gateway_scanner_bin")"
  printf '{"exec_stage":"%s","scanner_device":%s,"scanner_inode":%s,"scanner_sha256":"%s","schema":"codex-proxy-gateway-live-control-v1"}\n' \
    "$gateway_exec_stage_dir" "${scanner_identity% *}" "${scanner_identity#* }" "$scanner_sha" >"$gateway_live_stage_dir/control.json"
  [[ "$(stat -f '%u %Lp %l' "$gateway_live_stage_dir/control.json")" == "$(id -u) 600 1" ]] || gateway_fail stage_invalid

  gateway_phase=paid
  CODEX_PROXY_GATEWAY_ACCEPTANCE=1 \
  CODEX_PROXY_PRO_AUTH_FILE="$gateway_auth_file" \
  CODEX_PROXY_LIVE_EVIDENCE_STAGE="$gateway_live_stage_dir" \
  GOTRACEBACK=none "$gateway_live_test_bin" \
    -test.run '^TestGatewayLiveAcceptance$' -test.count=1 -test.timeout=45m 2>&1 | \
  GOTRACEBACK=none "$gateway_sanitizer_bin" sanitize-test-output >&2

  # The executables' secret check: they were built before arming and must
  # still be byte-identical, so no run could have written into them.
  gateway_phase=post_run
  gateway_verify_binary "$gateway_live_test_bin" || gateway_fail binary_invalid
  gateway_verify_binary "$gateway_sanitizer_bin" || gateway_fail binary_invalid
  [[ "$(gateway_sha256 "$gateway_live_test_bin")" == "$test_sha" ]] || gateway_fail binary_invalid
  [[ "$(gateway_sha256 "$gateway_sanitizer_bin")" == "$sanitizer_sha" ]] || gateway_fail binary_invalid
  rm -f -- "$gateway_live_test_bin" "$gateway_sanitizer_bin"
  gateway_live_test_bin=''
  gateway_sanitizer_bin=''

  gateway_phase=verify_stage
  [[ "$(go run ./cmd/gateway-acceptance live-evidence verify --stage "$gateway_live_stage_dir" </dev/null 2>/dev/null)" == verified ]] || gateway_fail stage_invalid
  gateway_scan "$gateway_live_stage_dir" "$gateway_repo_root"

  gateway_phase=retained
  printf '%s\n' "$gateway_live_stage_dir"
}

gateway_secret_scan() {
  [[ $# -eq 4 && "$1" == --stage && "$3" == --repo ]] || gateway_usage
  gateway_repo_check
  gateway_scan "$2" "$4"
  printf '%s\n' clean >&2
}

[[ $# -ge 1 ]] || gateway_usage
gateway_command="$1"
shift
case "$gateway_command" in
  capture) gateway_capture "$@" ;;
  secret-scan) gateway_secret_scan "$@" ;;
  *) gateway_usage ;;
esac

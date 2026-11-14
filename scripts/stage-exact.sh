#!/bin/zsh
set -eu

fail() { print -u2 -- "stage-exact: $*"; exit 1; }

repo_root="$(pwd -P)"
test "$PWD" = "$repo_root" || fail "run from the physical repository root"
test "$repo_root" = "$(git rev-parse --show-toplevel)" || fail "not at repository root"

# The plan digest pins this table source. A drifted plan is rejected before its
# Files allowlists can influence staging, so this remains a closed map.
plan="docs/superpowers/plans/2026-09-18-multi-provider-claude-codex-gateway.md"
plan_sha="3684dac9dda85b288270b223043ee9fdd3b069e1b6185bb934f3ca79f47adbf0"
[[ "$(shasum -a 256 "$plan" | awk '{print $1}')" == "$plan_sha" ]] || fail "frozen plan digest mismatch"

canonical_task() {
  case "$1" in
    3-review) print -r -- 3R ;;
    10a) print -r -- 10A ;;
    10b) print -r -- 10B ;;
    10c) print -r -- 10C ;;
    fix-*) print -r -- "${1#fix-}" ;;
    *) print -r -- "$1" ;;
  esac
}

raw_paths() {
	case "$1" in
	  4-review-approve) print -rl -- docs/superpowers/reviews/2026-09-18-phase0-prelive-review.md docs/superpowers/reviews/2026-09-18-phase0-approvals.jsonl; return ;;
	  4-review-reject) print -rl -- docs/superpowers/reviews/2026-09-18-phase0-prelive-review.md; return ;;
	  4) print -rl -- internal/transition/compatibility/fixture-'<sha256>'.json internal/transition/compatibility/record-'<sha256>'.json internal/transition/compatibility/state.json docs/PHASE0-GO-NO-GO.md; return ;;
	esac
  awk -v wanted="$1" '
    /^## Task / { task=$3; sub(":", "", task); active=0; seen=0; next }
    /^\*\*Files/ { active=1; seen=0; next }
    active && /^$/ { if (seen) active=0; next }
    active && /^- (Create|Modify|Append only sanitized evidence to)/ {
      seen=1
      if (task == wanted && match($0, /`[^`]+`/)) print substr($0, RSTART+1, RLENGTH-2)
    }
    active && /^- / { seen=1 }
  ' "$plan"
}

contains_path() {
  local sought="$1" entry
  shift
  for entry in "$@"; do [[ "$entry" == "$sought" ]] && return 0; done
  return 1
}

resolve_paths() {
  local task="$1" entry jq_bin state fixture_name record_name fixture_digest record_digest record binding
  local -a paths
  paths=("${(@f)$(raw_paths "$task")}")
  (( ${#paths} > 0 )) || fail "unknown task $task"
  if [[ "$task" != 4 ]]; then print -rl -- "${paths[@]}"; return; fi
  jq_bin="$(command -v jq)" || fail "jq is required for Task 4"
  state=internal/transition/compatibility/state.json
  [[ -f "$state" && ! -L "$state" ]] || fail "Task 4 state is not a regular file"
  cmp -s "$state" <("$jq_bin" -cS . "$state") || fail "Task 4 state is not canonical"
  "$jq_bin" -e 'keys==["fixture","record","schema","state"] and .schema=="codex-proxy/legacy-thinking-state/v1" and .state=="epoch1" and (.fixture|test("^fixture-[a-f0-9]{64}\\.json$")) and (.record|test("^record-[a-f0-9]{64}\\.json$"))' "$state" >/dev/null || fail "Task 4 state fields are invalid"
  fixture_name="$("$jq_bin" -r .fixture "$state")" || fail "Task 4 fixture field is invalid"
  record_name="$("$jq_bin" -r .record "$state")" || fail "Task 4 record field is invalid"
  fixture_digest="${fixture_name#fixture-}"; fixture_digest="${fixture_digest%.json}"
  record_digest="${record_name#record-}"; record_digest="${record_digest%.json}"
  record="internal/transition/compatibility/record-$record_digest.json"
  cmp -s "$record" <("$jq_bin" -cS . "$record") || fail "Task 4 record is not canonical"
  "$jq_bin" -e 'keys==["claude_code_build","epoch","native_model_ids","not_after","probe_fixture_sha256","schema"] and .epoch==1 and .schema=="codex-proxy/legacy-thinking-compat/v1" and .not_after=="2026-10-31T23:59:59Z" and (.probe_fixture_sha256|test("^[a-f0-9]{64}$"))' "$record" >/dev/null || fail "Task 4 record fields are invalid"
  binding="$("$jq_bin" -r .probe_fixture_sha256 "$record")" || fail "Task 4 record fixture binding is invalid"
  [[ "$binding" == "$fixture_digest" ]] || fail "Task 4 record fixture binding is invalid"
  for entry in "${paths[@]}"; do
    case "$entry" in
      *fixture-'<sha256>'.json) print -r -- "internal/transition/compatibility/fixture-$fixture_digest.json" ;;
      *record-'<sha256>'.json) print -r -- "internal/transition/compatibility/record-$record_digest.json" ;;
      *) print -r -- "$entry" ;;
    esac
  done
}

verify_dynamic() {
  local entry digest
  for entry in "$@"; do
    case "$entry" in
      internal/transition/compatibility/fixture-*.json|internal/transition/compatibility/record-*.json)
        digest="${entry##*-}"; digest="${digest%.json}"
        [[ "$digest" =~ '^[a-f0-9]{64}$' ]] || fail "invalid generated path $entry"
        [[ "$(shasum -a 256 "$entry" | awk '{print $1}')" == "$digest" ]] || fail "generated digest mismatch $entry"
        ;;
    esac
  done
}

check_set() {
  local command="$1" entry
  shift
  while IFS= read -r -d $'\0' entry; do
    [[ -z "$entry" ]] && continue
    contains_path "$entry" "$@" || fail "path outside task allowlist: $entry"
  done < <(eval "$command")
}

mode=stage
fix_mode=false
if [[ "$#" == 2 && "$1" == "--print-task" ]]; then
  task="$(canonical_task "$2")"; printed="$(raw_paths "$task")"; [[ -n "$printed" ]] || fail "unknown task $task"; print -r -- "$printed"; exit 0
elif [[ "$#" == 2 && "$1" == "--task" ]]; then
  [[ "$2" == fix-* ]] && fix_mode=true
  task="$(canonical_task "$2")"
elif [[ "$#" == 2 && "$1" == "--unstage-task" ]]; then
  mode=unstage; task="$(canonical_task "$2")"
else
  fail "usage: $0 --task TASK | --unstage-task TASK | --print-task TASK"
fi
[[ "$task" != */* && "$task" != .* && "$task" != "" ]] || fail "invalid task"
raw=("${(@f)$(raw_paths "$task")}")
(( ${#raw} > 0 )) || fail "unknown task $task"

if [[ "$mode" == unstage ]]; then
  cached_output="$(git diff --cached --name-only)"
  [[ -z "$cached_output" ]] && exit 0
  cached=("${(@f)cached_output}")
  paths=("${(@f)$(resolve_paths "$task")}")
  verify_dynamic "${paths[@]}"
  if [[ "$fix_mode" == false && ${#cached} != ${#paths} ]]; then fail "cached set is not the exact task map"; fi
  for entry in "${cached[@]}"; do contains_path "$entry" "${paths[@]}" || fail "cached path outside task allowlist: $entry"; done
  git reset -- "${paths[@]}"
  [[ -z "$(git diff --cached --name-only)" ]] || fail "index is not empty after unstage"
  exit 0
fi
paths=("${(@f)$(resolve_paths "$task")}")
verify_dynamic "${paths[@]}"
allowed_paths=("${paths[@]}")
changed=("${(@f)$(git diff --name-only; git diff --cached --name-only; git ls-files --others --exclude-standard)}")
unique_changed=()
for entry in "${changed[@]}"; do contains_path "$entry" "${unique_changed[@]}" || unique_changed+=("$entry"); done
(( ${#unique_changed} > 0 )) || fail "no changed task paths"
for entry in "${unique_changed[@]}"; do contains_path "$entry" "${allowed_paths[@]}" || fail "path outside task allowlist: $entry"; done
if [[ "$fix_mode" == false ]]; then
  (( ${#unique_changed} == ${#allowed_paths} )) || fail "ordinary task requires complete allowlist"
  for entry in "${allowed_paths[@]}"; do contains_path "$entry" "${unique_changed[@]}" || fail "ordinary task requires complete allowlist"; done
  paths=("${allowed_paths[@]}")
else
  paths=("${unique_changed[@]}")
fi
for entry in "${paths[@]}"; do [[ -f "$entry" && ! -L "$entry" ]] || fail "required path is missing, a directory, or a symlink: $entry"; done
check_set "git diff --name-only -z" "${paths[@]}"
check_set "git diff --cached --name-only -z" "${paths[@]}"
check_set "git ls-files --others --exclude-standard -z" "${paths[@]}"
for entry in "${paths[@]}"; do git add -- "$entry"; done
cached=("${(@f)$(git diff --cached --name-only)}")
for entry in "${cached[@]}"; do contains_path "$entry" "${paths[@]}" || fail "cached path outside task allowlist: $entry"; done
(( ${#cached} > 0 )) || fail "no task paths are staged"
(( ${#cached} == ${#paths} )) || fail "staged set is not exact"
for entry in "${paths[@]}"; do contains_path "$entry" "${cached[@]}" || fail "staged set is not exact"; done

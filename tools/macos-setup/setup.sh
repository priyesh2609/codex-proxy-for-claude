#!/bin/bash
# Run from an ordinary Terminal on the TARGET Mac, not from inside Claude Code.
set -euo pipefail
set +x
umask 077
HERE=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd -P)
usage() {
  cat <<'HELP'
Usage: bash setup.sh [--check | --install | --configure ROOT | --rollback-settings ROOT | --version ROOT]
  --check               Read-only package/platform/dependency preflight.
  --install             Interactive fresh installation (the default).
  --configure ROOT      Connect Claude after an installation; no service stop.
  --rollback-settings ROOT  Restore the setup's exact preimages, if unchanged since.
  --version ROOT        Show the package commit, router plugin and compatibility version.
No tokens are accepted on the command line. No existing service is stopped.
See RUNBOOK.md before starting. Close Claude before the configuration step.
HELP
}
case ${1:---install} in
  --help|-h) usage; exit 0 ;;
  --check|--install) [ $# -le 1 ] || { usage >&2; exit 2; } ;;
  --configure|--rollback-settings|--models|--version) [ $# -eq 2 ] || { usage >&2; exit 2; } ;;
  *) usage >&2; exit 2 ;;
esac
# This file and lib/install.sh are part of the same verified transfer archive.
. "$HERE/lib/install.sh"
main "${1:---install}" "${2:-}"

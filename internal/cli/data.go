package cli

import (
	"context"
	"errors"
	"fmt"
	"io"

	"codex-proxy-for-claude/internal/store"
)

// Fixed, value-free exits for `codex-proxy data`. No output ever names a
// path, file, or value.
const (
	dataExitOK             = 0
	dataExitInvalidGrammar = 2
	dataExitUnsafe         = 3
	dataExitBusy           = 4
	dataExitIO             = 5
	dataExitPreflight      = 6
)

// runData implements exactly:
//
//	codex-proxy data backup  --data-dir <canonical-absolute-source> --output <canonical-absolute-new-backup-dir>
//	codex-proxy data restore --backup <canonical-absolute-backup-dir> --data-dir <canonical-absolute-absent-or-empty-target>
//
// There are no positional aliases, `--flag=value` forms, reordered flags,
// environment fallbacks, or inferred directories.
func runData(ctx context.Context, args []string, stdout, stderr io.Writer, options Options) int {
	if len(args) != 5 || args[2] == "" || args[4] == "" {
		return dataFailure(stderr, dataExitInvalidGrammar, "invalid_grammar")
	}
	var err error
	switch {
	case args[0] == "backup" && args[1] == "--data-dir" && args[3] == "--output":
		err = store.BackupDataDir(ctx, args[2], args[4], store.BackupOptions{Lsof: options.DataLsof})
		if err == nil {
			fmt.Fprintln(stdout, "backup_complete")
			return dataExitOK
		}
	case args[0] == "restore" && args[1] == "--backup" && args[3] == "--data-dir":
		err = store.RestoreDataDir(ctx, args[2], args[4])
		if err == nil {
			fmt.Fprintln(stdout, "restore_complete")
			return dataExitOK
		}
	default:
		return dataFailure(stderr, dataExitInvalidGrammar, "invalid_grammar")
	}
	switch {
	case errors.Is(err, store.ErrDataDirBusy):
		return dataFailure(stderr, dataExitBusy, "data_dir_busy")
	case errors.Is(err, store.ErrUnsafePathOrManifest):
		return dataFailure(stderr, dataExitUnsafe, "unsafe_path_or_manifest")
	case errors.Is(err, store.ErrPreflightUnavailable):
		return dataFailure(stderr, dataExitPreflight, "preflight_unavailable")
	default:
		return dataFailure(stderr, dataExitIO, "io_or_fsync_failure")
	}
}

func dataFailure(stderr io.Writer, code int, result string) int {
	fmt.Fprintln(stderr, result)
	return code
}

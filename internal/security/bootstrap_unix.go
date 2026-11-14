//go:build darwin || linux

package security

import (
	"os"
	"path/filepath"
	"runtime/debug"
	"strings"
	"syscall"
)

type BootstrapFailure string

const (
	FailureTracebackSuppression BootstrapFailure = "traceback_suppression_failed"
	FailureCoreSuppression      BootstrapFailure = "core_dump_suppression_failed"
	bootstrapMarker                              = "_CODEX_PROXY_PRIVACY_REEXEC"
)

type bootstrapOps struct {
	executable func() (string, error)
	exec       func(string, []string, []string) error
	traceback  func(string)
	setlimit   func(int, *syscall.Rlimit) error
	getlimit   func(int, *syscall.Rlimit) error
}

// Bootstrap must run before configuration, credentials, or application goroutines.
// Re-exec is necessary because SetTraceback cannot lower the startup environment.
// Go exposes a normalized, first-key environment; duplicate raw OS keys have
// already been removed by os.Environ. bootstrap also validates raw input in tests.
func Bootstrap() BootstrapFailure {
	return bootstrap(os.Environ(), os.Args, bootstrapOps{os.Executable, syscall.Exec, debug.SetTraceback, syscall.Setrlimit, syscall.Getrlimit})
}
func bootstrap(env, args []string, ops bootstrapOps) BootstrapFailure {
	var traceCount, markerCount int
	var trace, marker string
	sanitized := make([]string, 0, len(env)+2)
	for _, entry := range env {
		switch {
		case strings.HasPrefix(entry, "GOTRACEBACK="):
			traceCount++
			trace = strings.TrimPrefix(entry, "GOTRACEBACK=")
		case strings.HasPrefix(entry, bootstrapMarker+"="):
			markerCount++
			marker = strings.TrimPrefix(entry, bootstrapMarker+"=")
		default:
			sanitized = append(sanitized, entry)
		}
	}
	exact := traceCount == 1 && trace == "none"
	if markerCount > 0 && (markerCount != 1 || marker != "1" || !exact) {
		return FailureTracebackSuppression
	}
	if !exact {
		executable, err := ops.executable()
		if err != nil || !filepath.IsAbs(executable) {
			return FailureTracebackSuppression
		}
		sanitized = append(sanitized, "GOTRACEBACK=none", bootstrapMarker+"=1")
		// Exec never returns on success. Any return is a bootstrap failure.
		_ = ops.exec(executable, args, sanitized)
		return FailureTracebackSuppression
	}
	ops.traceback("none")
	if err := ops.setlimit(syscall.RLIMIT_CORE, &syscall.Rlimit{Cur: 0, Max: 0}); err != nil {
		return FailureCoreSuppression
	}
	var limit syscall.Rlimit
	if err := ops.getlimit(syscall.RLIMIT_CORE, &limit); err != nil || limit.Cur != 0 || limit.Max != 0 {
		return FailureCoreSuppression
	}
	return ""
}

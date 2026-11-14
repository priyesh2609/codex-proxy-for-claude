package main

import (
	"codex-proxy-for-claude/internal/security"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
)

func main() {
	if failure := security.Bootstrap(); failure != "" {
		fmt.Fprintln(os.Stderr, failure)
		os.Exit(1)
	}
	if !suppressRuntimeStderr() {
		fmt.Fprintln(os.Stdout, "internal_failure")
		os.Exit(1)
	}
	ctx, stopSignals := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	stopQuit := security.InstallSIGQUIT(stopSignals, func(code string) { fmt.Fprintln(os.Stdout, code) })
	code := run(ctx, os.Args[1:], os.Stdout, (security.Scanner{}).Scan)
	stopQuit()
	stopSignals()
	os.Exit(code)
}

// A runtime throw is not a recoverable panic and can override traceback levels.
// Seal its OS-level output channel before arguments or input paths are touched.
func suppressRuntimeStderr() bool {
	fd, err := syscall.Open("/dev/null", syscall.O_WRONLY|syscall.O_CLOEXEC|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return false
	}
	if fd != 2 {
		defer syscall.Close(fd)
	}
	var before, after syscall.Stat_t
	if syscall.Fstat(fd, &before) != nil || before.Mode&syscall.S_IFMT != syscall.S_IFCHR {
		return false
	}
	if fd != 2 && syscall.Dup2(fd, 2) != nil {
		return false
	}
	return syscall.Fstat(2, &after) == nil && before.Dev == after.Dev && before.Ino == after.Ino && before.Rdev == after.Rdev && before.Mode == after.Mode
}

func run(ctx context.Context, args []string, out io.Writer, scan func(context.Context, security.ScanOptions) error) (code int) {
	code = 1
	defer func() {
		if recover() != nil {
			fmt.Fprintln(out, "internal_failure")
			code = 1
		}
	}()
	fail := func() int { fmt.Fprintln(out, "invalid_input"); return 1 }
	if len(args) == 0 || args[0] != "scan" {
		return fail()
	}
	f := flag.NewFlagSet("scan", flag.ContinueOnError)
	f.SetOutput(io.Discard)
	var o security.ScanOptions
	f.StringVar(&o.Repo, "repo", "", "")
	f.StringVar(&o.Stage, "stage", "", "")
	f.StringVar(&o.Compat, "compat", "", "")
	seen := map[string]bool{}
	for i := 1; i < len(args); i += 2 {
		if i+1 >= len(args) || seen[args[i]] || strings.Contains(args[i], "=") {
			return fail()
		}
		seen[args[i]] = true
	}
	if f.Parse(args[1:]) != nil || f.NArg() != 0 || o.Repo == "" {
		return fail()
	}
	for _, path := range []string{o.Repo, o.Stage, o.Compat} {
		if path != "" && (!filepath.IsAbs(path) || filepath.Clean(path) != path || path == "/tmp" || path == "/var" || strings.HasPrefix(path, "/tmp/") || strings.HasPrefix(path, "/var/")) {
			return fail()
		}
	}
	if strings.HasPrefix(o.Stage, "/private/tmp/codex-proxy-phase0.") {
		binary, err := os.Executable()
		if err != nil || security.ValidateScannerBinding(o.Repo, o.Stage, binary) != nil {
			return fail()
		}
	}
	if err := scan(ctx, o); err != nil {
		for _, closed := range []error{security.ErrScanRejected, security.ErrSecretDetected, security.ErrScanIO, security.ErrScanCanceled, security.ErrScanInternal} {
			if errors.Is(err, closed) {
				fmt.Fprintln(out, closed)
				return 1
			}
		}
		fmt.Fprintln(out, "internal_failure")
		return 1
	}
	fmt.Fprintln(out, "clean")
	return 0
}

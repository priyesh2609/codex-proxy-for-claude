// Command claude-settings-preimage is the protected, offline Claude Code
// settings capture/seal/restore helper. It prints exactly one fixed,
// value-free result line on stdout and never prints settings bytes, paths,
// digests, or identities.
package main

import (
	"codex-proxy-for-claude/internal/security"
	"codex-proxy-for-claude/internal/settingsbackup"
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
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
	code := run(ctx, os.Args[1:], os.Stdout, settingsbackup.DefaultEnv())
	// Every settings/preimage buffer is zeroed and every sensitive descriptor
	// closed inside run before the signal guard is released.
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

// commands is the literal grammar: each command's flags in this exact order,
// every one required exactly once, "=value" forms and extras rejected. A
// trailing "=" marks a flag that takes the following nonempty argument.
var commands = map[string][]string{
	"capture":         {"--settings=", "--backup=", "--offline"},
	"abandon-capture": {"--backup="},
	"verify":          {"--backup="},
	"seal-current":    {"--settings=", "--backup=", "--offline"},
	"restore":         {"--backup=", "--settings=", "--offline"},
}

func parse(args []string) (string, map[string]string, bool) {
	if len(args) == 0 {
		return "", nil, false
	}
	shape, ok := commands[args[0]]
	if !ok {
		return "", nil, false
	}
	got := map[string]string{}
	i := 1
	for _, flag := range shape {
		name, takes := flag, false
		if flag[len(flag)-1] == '=' {
			name, takes = flag[:len(flag)-1], true
		}
		if i >= len(args) || args[i] != name {
			return "", nil, false
		}
		i++
		if takes {
			if i >= len(args) || args[i] == "" {
				return "", nil, false
			}
			got[name] = args[i]
			i++
		}
	}
	if i != len(args) {
		return "", nil, false
	}
	return args[0], got, true
}

func run(ctx context.Context, args []string, out io.Writer, env settingsbackup.Env) (code int) {
	code = 1
	defer func() {
		if recover() != nil {
			fmt.Fprintln(out, "internal_failure")
			code = 1
		}
	}()
	command, flags, ok := parse(args)
	var err error
	switch {
	case !ok:
		err = settingsbackup.ErrInvalidGrammar
	case command == "capture":
		err = settingsbackup.Capture(ctx, env, flags["--settings"], flags["--backup"])
	case command == "abandon-capture":
		err = settingsbackup.AbandonCapture(ctx, env, flags["--backup"])
	case command == "verify":
		err = settingsbackup.Verify(ctx, env, flags["--backup"])
	case command == "seal-current":
		err = settingsbackup.SealCurrent(ctx, env, flags["--settings"], flags["--backup"])
	case command == "restore":
		err = settingsbackup.Restore(ctx, env, flags["--backup"], flags["--settings"])
	}
	result, exit := settingsbackup.Result(err)
	fmt.Fprintln(out, result)
	return exit
}

//go:build liveacceptance

package acceptance

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"runtime"
	"runtime/debug"
	"syscall"
	"testing"

	"codex-proxy-for-claude/internal/phase0"
	"codex-proxy-for-claude/internal/security"
)

// TestMain is the first code of the live test binary. The shared pre-secret
// bootstrap runs before m.Run, any auth or stdin access, filesystem or
// network work, or goroutine: a one-time GOTRACEBACK=none re-exec plus a
// verified zero core limit. Signal handling is stopped only after every test
// (and its sensitive cleanup) returned.
func TestMain(m *testing.M) {
	if failure := security.Bootstrap(); failure != "" {
		fmt.Fprintln(os.Stderr, failure)
		os.Exit(1)
	}
	ctx, stopSignals := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	stopQuit := security.InstallSIGQUIT(stopSignals, func(code string) { fmt.Fprintln(os.Stdout, code) })
	code := security.PanicBoundary(os.Stdout, func() int { return liveMain(ctx, m) })
	stopQuit()
	stopSignals()
	os.Exit(code)
}

func liveMain(ctx context.Context, m *testing.M) int {
	taggedTestMainPresent = true
	liveRootContext = ctx
	switch role := os.Getenv(GatewayRoleEnv); role {
	case "":
		// A runtime throw ignores GOTRACEBACK and prints goroutine stacks to
		// fd 2. Seal fd 2 before any test, auth, or stage work; every fixed
		// line and all testing output travel on stdout.
		if !sealRuntimeStderr() {
			fmt.Fprintln(os.Stdout, "stderr_seal_failed")
			return 1
		}
	case GatewayLaunchRole:
		// The same-binary launcher: Phase 0's single closed-environment
		// builder reads the local key from the fd-3 pipe and execs plain
		// interactive claude in place. It returns only on rejection.
		return phase0.RunCLI(ctx, []string{"probe-secret-launch", "claude"}, io.Discard, io.Discard)
	default:
		return 1
	}
	if mode := os.Getenv(liveCrashCanaryEnv); mode != "" {
		return runLiveCrashCanary(ctx, mode)
	}
	return m.Run()
}

// runLiveCrashCanary exercises the real bootstrap state of this binary for
// TestLiveCrashPrivacy. It refuses to run when armed.
func runLiveCrashCanary(ctx context.Context, mode string) int {
	if liveArmed() {
		return 1
	}
	secret := []byte(os.Getenv(liveCrashSecretEnv))
	defer runtime.KeepAlive(secret)
	switch mode {
	case "limits":
		var limit syscall.Rlimit
		if syscall.Getrlimit(syscall.RLIMIT_CORE, &limit) != nil || limit.Cur != 0 || limit.Max != 0 {
			return 9
		}
		if os.Getenv("GOTRACEBACK") != "none" || os.Getenv("_CODEX_PROXY_PRIVACY_REEXEC") != "1" {
			return 10
		}
		fmt.Fprintln(os.Stdout, "crash_canary limits_ok")
		return 0
	case "panic":
		panic(string(secret))
	case "goroutine-panic":
		done := make(chan struct{})
		go func() {
			defer close(done)
			defer runtime.KeepAlive(secret)
			panic("fixed_goroutine_panic")
		}()
		<-done
		return 0
	case "fatal":
		debug.SetMaxStack(1 << 20)
		return liveCanaryRecurse(secret, 0)
	case "sigquit":
		fmt.Fprintln(os.Stdout, "crash_canary ready")
		<-ctx.Done()
		return 3
	}
	return 1
}

//go:noinline
func liveCanaryRecurse(secret []byte, depth int) int {
	var frame [256]byte
	copy(frame[:], secret)
	return liveCanaryRecurse(secret, depth+1) + int(frame[depth%len(frame)])
}

// sealRuntimeStderr points fd 2 at /dev/null and proves the replacement.
func sealRuntimeStderr() bool {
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
	return syscall.Fstat(2, &after) == nil && before.Dev == after.Dev && before.Ino == after.Ino && before.Rdev == after.Rdev
}

//go:build darwin || linux

package security

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestTracebackRuntimeObservableEnvironment(t *testing.T) {
	if mode := os.Getenv("TRACEBACK_STATE_HELPER"); mode != "" {
		if mode == "launch" {
			// os/exec deduplicates Env, so use Exec to exercise the real runtime's
			// first-key semantics before os.Environ normalizes duplicate keys.
			env := []string{"TRACEBACK_STATE_HELPER=child"}
			switch os.Getenv("TRACEBACK_STATE_CASE") {
			case "strong-first":
				env = append(env, "GOTRACEBACK=all", "GOTRACEBACK=none")
			case "none-first":
				env = append(env, "GOTRACEBACK=none", "GOTRACEBACK=all")
			case "bad-child":
				env = append(env, bootstrapMarker+"=1", "GOTRACEBACK=all", "GOTRACEBACK=none")
			case "valid-child":
				env = append(env, bootstrapMarker+"=1", "GOTRACEBACK=none")
			case "absent":
			}
			executable, err := os.Executable()
			if err != nil {
				os.Exit(12)
			}
			if syscall.Exec(executable, os.Args, env) != nil {
				os.Exit(13)
			}
			os.Exit(14)
		}
		if failure := Bootstrap(); failure != "" {
			fmt.Fprintln(os.Stdout, failure)
			os.Exit(1)
		}
		if os.Getenv("GOTRACEBACK") != "none" {
			os.Exit(15)
		}
		fmt.Fprintf(os.Stdout, "guard_ok marker=%s\n", os.Getenv(bootstrapMarker))
		os.Exit(0)
	}
	for name, want := range map[string]string{"absent": "guard_ok marker=1\n", "strong-first": "guard_ok marker=1\n", "none-first": "guard_ok marker=\n", "valid-child": "guard_ok marker=1\n", "bad-child": "traceback_suppression_failed\n"} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestTracebackRuntimeObservableEnvironment$")
			cmd.Env = []string{"TRACEBACK_STATE_HELPER=launch", "TRACEBACK_STATE_CASE=" + name}
			cmd.Dir = t.TempDir()
			out, err := cmd.CombinedOutput()
			if string(out) != want || (name == "bad-child") != (err != nil) {
				t.Fatalf("observable environment %v %q", err, out)
			}
		})
	}
}

func fakeBootstrap(t *testing.T) (bootstrapOps, *[]string) {
	t.Helper()
	calls := []string{}
	ops := bootstrapOps{
		executable: func() (string, error) { calls = append(calls, "executable"); return "/absolute/executable", nil },
		exec: func(string, []string, []string) error {
			calls = append(calls, "exec")
			return errors.New("private-os-error")
		},
		traceback: func(s string) {
			if s != "none" {
				t.Fatal(s)
			}
			calls = append(calls, "traceback")
		},
		setlimit: func(r int, l *syscall.Rlimit) error {
			if r != syscall.RLIMIT_CORE || l.Cur != 0 || l.Max != 0 {
				t.Fatal("wrong limit")
			}
			calls = append(calls, "set")
			return nil
		},
		getlimit: func(r int, l *syscall.Rlimit) error { calls = append(calls, "get"); *l = syscall.Rlimit{}; return nil },
	}
	return ops, &calls
}

func TestTracebackReexecExactEnvironmentAndArguments(t *testing.T) {
	for _, env := range [][]string{{"SAFE=canary"}, {"GOTRACEBACK=all"}, {"GOTRACEBACK=none", "GOTRACEBACK=all"}} {
		ops, calls := fakeBootstrap(t)
		argv := []string{"private-argv", "a b", ""}
		ops.exec = func(path string, args, environment []string) error {
			*calls = append(*calls, "exec")
			if path != "/absolute/executable" || !reflect.DeepEqual(args, argv) {
				t.Fatal("executable/argv changed")
			}
			var trace, marker int
			for _, s := range environment {
				if strings.HasPrefix(s, "GOTRACEBACK=") {
					trace++
					if s != "GOTRACEBACK=none" {
						t.Fatal(s)
					}
				}
				if strings.HasPrefix(s, bootstrapMarker+"=") {
					marker++
					if s != bootstrapMarker+"=1" {
						t.Fatal(s)
					}
				}
			}
			if trace != 1 || marker != 1 {
				t.Fatal(environment)
			}
			if len(env) == 1 && env[0] == "SAFE=canary" && environment[0] != "SAFE=canary" {
				t.Fatal("unrelated environment lost")
			}
			return errors.New("private exec error")
		}
		if code := bootstrap(env, argv, ops); code != FailureTracebackSuppression {
			t.Fatal(code)
		}
		if !reflect.DeepEqual(*calls, []string{"executable", "exec"}) {
			t.Fatal(*calls)
		}
	}
}

func TestMainBootstrapRealCommandsFailBeforeRunner(t *testing.T) {
	for _, name := range []string{"codex-proxy", "phase0-capture"} {
		t.Run(name, func(t *testing.T) {
			bin := filepath.Join(t.TempDir(), name)
			build := exec.Command("go", "build", "-o", bin, "./cmd/"+name)
			build.Dir = "../.."
			if out, err := build.CombinedOutput(); err != nil {
				t.Fatalf("build %v %s", err, out)
			}
			arg := "version"
			if name == "phase0-capture" {
				arg = "--help"
			}
			for _, badMarker := range []bool{false, true} {
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				cmd := exec.CommandContext(ctx, bin, arg)
				cmd.Dir = t.TempDir()
				cmd.Env = []string{"GOTRACEBACK=all", "PRIVACY_CANARY=command-private-canary", "CONFIG_PATH=" + filepath.Join(cmd.Dir, "nonexistent-private-config"), "DATA_DIR=" + cmd.Dir}
				if badMarker {
					cmd.Env = append(cmd.Env, bootstrapMarker+"=1")
				}
				out, err := cmd.CombinedOutput()
				cancel()
				if badMarker {
					if err == nil || string(out) != "traceback_suppression_failed\n" {
						t.Fatalf("bootstrap failure output %v %q", err, out)
					}
				} else {
					if err != nil || len(out) == 0 || strings.Contains(string(out), "private-canary") {
						t.Fatalf("command regression %v %q", err, out)
					}
				}
				files, err := os.ReadDir(cmd.Dir)
				if err != nil || len(files) != 0 {
					t.Fatalf("command wrote artifacts %v %v", files, err)
				}
			}
		})
	}
}

func TestTracebackRejectsBadMarkersAndExecFailures(t *testing.T) {
	for _, env := range [][]string{{bootstrapMarker + "=bad", "GOTRACEBACK=none"}, {bootstrapMarker + "=1"}, {bootstrapMarker + "=1", "GOTRACEBACK=all"}, {bootstrapMarker + "=1", "GOTRACEBACK=none", bootstrapMarker + "=1"}, {bootstrapMarker + "=1", "GOTRACEBACK=none", "GOTRACEBACK=none"}} {
		ops, calls := fakeBootstrap(t)
		if got := bootstrap(env, nil, ops); got != FailureTracebackSuppression {
			t.Fatal(got)
		}
		if len(*calls) != 0 {
			t.Fatal(*calls)
		}
	}
	for _, bad := range []string{"error", "relative"} {
		ops, _ := fakeBootstrap(t)
		ops.executable = func() (string, error) {
			if bad == "error" {
				return "", errors.New("canary")
			}
			return "relative", nil
		}
		if bootstrap(nil, nil, ops) != FailureTracebackSuppression {
			t.Fatal(bad)
		}
	}
}

func TestCoreTracebackAndVerifiedZeroLimits(t *testing.T) {
	for _, env := range [][]string{{"GOTRACEBACK=none"}, {"GOTRACEBACK=none", bootstrapMarker + "=1"}} {
		ops, calls := fakeBootstrap(t)
		if code := bootstrap(env, nil, ops); code != "" {
			t.Fatal(code)
		}
		if !reflect.DeepEqual(*calls, []string{"traceback", "set", "get"}) {
			t.Fatal(*calls)
		}
	}
	for _, failure := range []string{"set", "get", "soft", "hard"} {
		t.Run(failure, func(t *testing.T) {
			ops, _ := fakeBootstrap(t)
			if failure == "set" {
				ops.setlimit = func(int, *syscall.Rlimit) error { return errors.New("canary") }
			} else {
				ops.getlimit = func(_ int, l *syscall.Rlimit) error {
					switch failure {
					case "get":
						return errors.New("canary")
					case "soft":
						l.Cur = 1
					case "hard":
						l.Max = 1
					}
					return nil
				}
			}
			if bootstrap([]string{"GOTRACEBACK=none"}, nil, ops) != FailureCoreSuppression {
				t.Fatal("guard accepted")
			}
		})
	}
}

func TestCrashPrivacy(t *testing.T) {
	// A standalone executable permits a real runtime deadlock, unlike the testing harness.
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	dir, err := os.MkdirTemp(root, ".privacy-test-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	source := `package main
import("codex-proxy-for-claude/internal/security";"fmt";"os";"runtime";"syscall")
func main(){if c:=security.Bootstrap();c!=""{fmt.Fprintln(os.Stderr,c);os.Exit(1)};var r syscall.Rlimit;if syscall.Getrlimit(syscall.RLIMIT_CORE,&r)!=nil||r.Cur!=0||r.Max!=0{os.Exit(9)};secret:=os.Getenv("PRIVACY_CANARY");switch os.Args[1]{case "panic":defer runtime.KeepAlive(secret);panic("fixed_panic");case "deadlock":defer runtime.KeepAlive(secret);select{}}}
`
	src := filepath.Join(dir, "main.go")
	if err := os.WriteFile(src, []byte(source), 0600); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(t.TempDir(), "probe")
	cmd := exec.Command("go", "build", "-o", bin, src)
	cmd.Dir = root
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build: %v %s", err, out)
	}
	for mode, want := range map[string]string{"panic": "panic: fixed_panic\n", "deadlock": "fatal error: all goroutines are asleep - deadlock!\n"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, bin, mode, "argv-private-canary")
			cmd.Env = []string{"GOTRACEBACK=crash", "PRIVACY_CANARY=environment-private-canary"}
			cmd.Dir = t.TempDir()
			out, err := cmd.CombinedOutput()
			if err == nil || ctx.Err() != nil {
				t.Fatalf("crash err %v context %v", err, ctx.Err())
			}
			if string(out) != want {
				t.Fatalf("unexpected crash output: %q", out)
			}
			files, err := os.ReadDir(cmd.Dir)
			if err != nil || len(files) != 0 {
				t.Fatalf("crash artifacts: %v %v", files, err)
			}
		})
	}
}

package main

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// buildTool compiles the real command so main's bootstrap, signal, and panic
// boundaries are exercised exactly as the capture wrapper runs them.
func buildTool(t *testing.T) string {
	t.Helper()
	binary := filepath.Join(t.TempDir(), "gateway-acceptance")
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "go", "build", "-o", binary, ".")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build: %v %s", err, out)
	}
	return binary
}

func TestLiveEvidenceCommandGrammarIsClosed(t *testing.T) {
	t.Parallel()
	for _, args := range [][]string{nil, {"sanitize-test-output", "extra"}, {"live-evidence"}, {"live-evidence", "verify", "--stage=x"}, {"unknown"}} {
		var out bytes.Buffer
		code := run(context.Background(), args, strings.NewReader(""), &out)
		if code == 0 || (out.String() != "invalid_grammar\n" && out.String() != "destination_invalid\n") {
			t.Fatalf("%q: %d %q", args, code, out.String())
		}
	}
	binary := buildTool(t)
	repo, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	repo, err = filepath.EvalSymlinks(repo)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		dir  string
		args []string
		want string
	}{
		{repo, []string{"live-evidence", "verify", "--stage", "/private/tmp/codex-proxy-live-evidence.ZZ0000"}, "stage_invalid\n"},
		{repo, []string{"live-evidence", "verify", "--stage", "/private/tmp/elsewhere"}, "invalid_grammar\n"},
		{repo, []string{"live-evidence", "finalize", "--stage", "/private/tmp/codex-proxy-live-evidence.ZZ0000", "--evidence-commit", "HEAD"}, "stage_invalid\n"},
		{t.TempDir(), []string{"live-evidence", "verify", "--stage", "/private/tmp/codex-proxy-live-evidence.ZZ0000"}, "destination_invalid\n"},
	} {
		cmd := exec.Command(binary, c.args...)
		cmd.Dir = c.dir
		cmd.Env = []string{"PATH=" + os.Getenv("PATH")}
		out, err := cmd.CombinedOutput()
		if err == nil || string(out) != c.want {
			t.Fatalf("%q in %s: %v %q", c.args, c.dir, err, out)
		}
	}
}

// TestSanitizerCrashPrivacy runs the built sanitizer as the paid pipeline does:
// raw bytes (including a canary) arrive on stdin and only closed codes leave;
// SIGQUIT produces the fixed line and no goroutine dump; stdin is the only
// input it reads.
func TestSanitizerCrashPrivacy(t *testing.T) {
	binary := buildTool(t)
	canary := "SANITIZER-PRIVATE-CANARY-51b2"
	sanitize := func(input string) (string, int) {
		cmd := exec.Command(binary, "sanitize-test-output")
		cmd.Env = []string{"GOTRACEBACK=crash"}
		cmd.Dir = t.TempDir()
		cmd.Stdin = strings.NewReader(input)
		out, err := cmd.CombinedOutput()
		code := 0
		if exit, ok := err.(*exec.ExitError); ok {
			code = exit.ExitCode()
		} else if err != nil {
			t.Fatal(err)
		}
		if files, _ := os.ReadDir(cmd.Dir); len(files) != 0 {
			t.Fatalf("sanitizer wrote files: %v", files)
		}
		return string(out), code
	}
	if out, code := sanitize("PASS\n"); code != 0 || out != "test_pass\n" {
		t.Fatalf("pass: %d %q", code, out)
	}
	for _, input := range []string{
		"panic: " + canary + "\ngoroutine 1 [running]:\nmain.main()\n",
		"--- FAIL: TestGatewayLiveAcceptance (0.10s)\n    gateway_live_test.go:9: " + canary + "\nFAIL\n",
		strings.Repeat(canary, 400) + "\n",
		canary,
	} {
		out, code := sanitize(input)
		if code == 0 || strings.Contains(out, canary) || strings.Contains(out, "goroutine") || strings.Contains(out, "main.main") {
			t.Fatalf("sanitizer leaked or passed: %d %q", code, out)
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, binary, "sanitize-test-output")
	cmd.Env = []string{"GOTRACEBACK=crash"}
	cmd.Dir = t.TempDir()
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out := &lockedBuffer{}
	cmd.Stdout, cmd.Stderr = out, out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	if _, err := stdin.Write([]byte(canary + "\n")); err != nil {
		t.Fatal(err)
	}
	for !strings.Contains(out.String(), "unrecognized_output\n") {
		if ctx.Err() != nil {
			t.Fatal("sanitizer never classified the line")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := cmd.Process.Signal(syscall.SIGQUIT); err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)
	_ = stdin.Close()
	err = cmd.Wait()
	if exit, ok := err.(*exec.ExitError); !ok || exit.ExitCode() == 0 {
		t.Fatalf("quit exit %v", err)
	}
	raw := out.String()
	if raw != "unrecognized_output\nsignal_quit\ncanceled\n" || strings.Contains(raw, canary) || strings.Contains(raw, "goroutine") {
		t.Fatalf("quit output %q", raw)
	}
}

type lockedBuffer struct {
	mu     sync.Mutex
	buffer bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buffer.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buffer.String()
}

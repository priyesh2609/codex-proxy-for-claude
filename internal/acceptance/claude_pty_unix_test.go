//go:build darwin || linux

package acceptance

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"codex-proxy-for-claude/internal/security"
)

// Fake children: this test binary re-executed with fakeClaudeModeEnv set. It
// imitates just enough of the Claude Code terminal (prompt marker, echo,
// replies, one permission prompt) to drive the real PTY driver and the real
// scenario function; it never contacts anything.
const (
	fakeClaudeModeEnv = "CODEX_PROXY_FAKE_CLAUDE"
	fakeClaudeKeyEnv  = "CODEX_PROXY_FAKE_CLAUDE_KEY_SHA256"
	fakeClaudePrompt  = "❯ "
)

func TestClaudePTYFakeChild(t *testing.T) {
	mode := os.Getenv(fakeClaudeModeEnv)
	if mode == "" {
		return
	}
	os.Exit(fakeClaudeMain(mode))
}

func fakeClaudeMain(mode string) int {
	if want := os.Getenv(fakeClaudeKeyEnv); want != "" {
		pipe := os.NewFile(3, "key")
		key, err := io.ReadAll(io.LimitReader(pipe, 64))
		sum := sha256.Sum256(key)
		clear(key)
		if err != nil || hex.EncodeToString(sum[:]) != want {
			return 7
		}
	}
	out := os.Stdout
	write := func(s string) { _, _ = io.WriteString(out, s) }
	lines := bufio.NewScanner(os.Stdin)
	readLine := func() (string, bool) {
		if !lines.Scan() {
			return "", false
		}
		return strings.ReplaceAll(lines.Text(), "\x15", ""), true
	}
	fixture := func() string {
		body, err := os.ReadFile(gatewayFixtureName)
		if err != nil {
			return "NO-FIXTURE"
		}
		return strings.TrimSpace(string(body))
	}
	switch mode {
	case "hang":
		write("Welcome\r\n" + fakeClaudePrompt)
		select {}
	case "noprompt":
		write("starting without a prompt\r\n")
		select {}
	case "flood":
		chunk := strings.Repeat("flood-output ", 4096)
		for {
			write(chunk)
		}
	case "forbidden":
		write("Update available! Run claude update\r\n" + fakeClaudePrompt)
		select {}
	case "crash":
		write(fakeClaudePrompt)
		readLine()
		return 3
	case "grandchild":
		cmd := exec.Command("/bin/sleep", "300")
		if cmd.Start() != nil {
			return 9
		}
		if os.WriteFile("grandchild.pid", []byte(strconv.Itoa(cmd.Process.Pid)), 0o600) != nil {
			return 9
		}
		write("GRANDCHILD READY\r\n" + fakeClaudePrompt)
		select {}
	}
	write("Claude Code (fake)\r\n" + fakeClaudePrompt)
	for {
		line, ok := readLine()
		if !ok {
			return 4
		}
		switch {
		case line == "/exit":
			write("\r\nbye\r\n")
			return 0
		case strings.HasPrefix(line, "/model "):
			write("\r\nSet model to " + strings.TrimPrefix(line, "/model ") + "\r\n" + fakeClaudePrompt)
		case line == "/context":
			write("\r\nContext usage 12%\r\n" + fakeClaudePrompt)
		case strings.Contains(line, "NATIVE immediately"):
			write("\r\nNATIVEREADY\r\n" + fakeClaudePrompt)
		case strings.Contains(line, "CODEX immediately"):
			write("\r\nCODEXREADY\r\n" + fakeClaudePrompt)
		case strings.Contains(line, "Read tool"):
			if mode == "scenario-permission" || mode == "double-permission" {
				write("\r\nRead(" + gatewayFixtureName + ")\r\nDo you want to proceed?\r\n❯ 1. Yes\r\n  2. No\r\n")
				if _, ok := readLine(); !ok {
					return 5
				}
				if mode == "double-permission" {
					write("\r\nBash(cat " + gatewayFixtureName + ")\r\nDo you want to proceed?\r\n")
					if _, ok := readLine(); !ok {
						return 5
					}
				}
			}
			write("\r\n" + fixture() + "\r\n" + fakeClaudePrompt)
		case strings.Contains(line, "RECALL"):
			write("\r\n" + fixture() + "RECALL\r\n" + fakeClaudePrompt)
		default:
			write("\r\n" + fakeClaudePrompt)
		}
	}
}

func fastClaudeTiming() claudeTiming {
	return claudeTiming{Quiet: 150 * time.Millisecond, SubmitGap: 20 * time.Millisecond, Poll: 5 * time.Millisecond, Step: 10 * time.Second, Exit: 3 * time.Second}
}

type fakeClaudeOptions struct {
	mode      string
	workspace string
	key       []byte
	timing    claudeTiming
	limit     int
}

// startFakeClaude runs the fake child through the real PTY driver.
func startFakeClaude(t *testing.T, ctx context.Context, o fakeClaudeOptions) (*ptySession, error) {
	t.Helper()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if o.workspace == "" {
		o.workspace = t.TempDir()
	}
	if o.timing == (claudeTiming{}) {
		o.timing = fastClaudeTiming()
	}
	if o.limit == 0 {
		o.limit = 1 << 20
	}
	env := []string{fakeClaudeModeEnv + "=" + o.mode, "GOTRACEBACK=none", "TERM=xterm-256color"}
	if o.key != nil {
		sum := sha256.Sum256(o.key)
		env = append(env, fakeClaudeKeyEnv+"="+hex.EncodeToString(sum[:]))
	}
	return startClaudePTY(ctx, ptyOptions{Path: executable, Args: []string{"-test.run=^TestClaudePTYFakeChild$"}, Env: env, Dir: o.workspace, Key: o.key, OutputLimit: o.limit, Timing: o.timing})
}

func writeFixture(t *testing.T, dir, nonce string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, gatewayFixtureName), []byte("ACCEPTANCEFIXTURE"+nonce+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestClaudePTYDrivesTheScriptedSessionWithOneApproval(t *testing.T) {
	t.Parallel()
	workspace := t.TempDir()
	nonce := "0a1b2c3d4e5f60718293a4b5"
	writeFixture(t, workspace, nonce)
	key := []byte("cdx" + "_" + strings.Repeat("K", 32))
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	session, err := startFakeClaude(t, ctx, fakeClaudeOptions{mode: "scenario-permission", workspace: workspace, key: key})
	if err != nil {
		t.Fatal(err)
	}
	defer session.Destroy()
	facts, err := driveGatewayScenario(ctx, session, "gpt-claude-pro-5-5-normal", []byte(nonce))
	if err != nil {
		t.Fatalf("scenario: %v", err)
	}
	if !facts.nativeReady || !facts.codexReady || !facts.codexTool || !facts.nativeRecall || !facts.contextShown || facts.approvals != 1 {
		t.Fatalf("facts %+v", facts)
	}
	if err := session.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	// The key reached the child only through the fd-3 pipe; the terminal
	// capture never contains it.
	if err := session.ScanOutput(context.Background(), security.Scanner{Secrets: [][]byte{key}}); err != nil {
		t.Fatalf("terminal capture holds a secret: %v", err)
	}
	session.Destroy()
	if session.output != nil {
		t.Fatal("terminal capture not zeroed")
	}
}

func TestClaudePTYRejectsUnsafeLaunchesBeforeSpawning(t *testing.T) {
	t.Parallel()
	marker := filepath.Join(t.TempDir(), "spawned")
	for _, c := range []struct {
		args []string
		env  []string
	}{
		{args: []string{marker, "--bare"}},
		{args: []string{marker, "--BARE=1"}},
		{args: []string{marker, "--dangerously-skip-permissions"}},
		{args: []string{marker, "--permission-mode", "bypassPermissions"}},
		{args: []string{marker}, env: []string{"ANTHROPIC_API_KEY=x"}},
		{args: []string{marker}, env: []string{"ANTHROPIC_AUTH_TOKEN=x"}},
		{args: []string{marker}, env: []string{"ANTHROPIC_CUSTOM_HEADERS=x"}},
		{args: []string{marker}, env: []string{"A=1", "A=2"}},
		{args: []string{marker}, env: []string{"NOEQUALS"}},
		{args: []string{marker + "\n"}},
	} {
		_, err := startClaudePTY(context.Background(), ptyOptions{Path: "/usr/bin/touch", Args: c.args, Env: c.env, Dir: t.TempDir(), OutputLimit: 1024, Timing: fastClaudeTiming()})
		if !errors.Is(err, errClaudePTY) {
			t.Fatalf("%v %v accepted: %v", c.args, c.env, err)
		}
	}
	if _, err := os.Lstat(marker); !os.IsNotExist(err) {
		t.Fatal("a rejected launch spawned a process")
	}
	for _, o := range []ptyOptions{
		{Path: "", Dir: "/", OutputLimit: 1, Timing: fastClaudeTiming()},
		{Path: "/usr/bin/true", Dir: "", OutputLimit: 1, Timing: fastClaudeTiming()},
		{Path: "/usr/bin/true", Dir: "/", OutputLimit: 0, Timing: fastClaudeTiming()},
		{Path: "/usr/bin/true", Dir: "/", OutputLimit: 1, Timing: claudeTiming{}},
		{Path: "/usr/bin/true", Dir: "/", OutputLimit: 32 << 20, Timing: fastClaudeTiming()},
	} {
		if _, err := startClaudePTY(context.Background(), o); err == nil {
			t.Fatalf("invalid options accepted: %+v", o)
		}
	}
}

func TestClaudePTYTimeoutAndPromptMismatch(t *testing.T) {
	t.Parallel()
	timing := fastClaudeTiming()
	timing.Step = 400 * time.Millisecond
	for _, mode := range []string{"hang", "noprompt"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			session, err := startFakeClaude(t, ctx, fakeClaudeOptions{mode: mode, timing: timing})
			if err != nil {
				t.Fatal(err)
			}
			defer session.Destroy()
			started := time.Now()
			var waitErr error
			if mode == "hang" {
				if err := session.WaitIdle(ctx); err != nil {
					t.Fatalf("idle: %v", err)
				}
				waitErr = session.WaitFor(ctx, []byte("NEVER-PRINTED"))
			} else {
				waitErr = session.WaitIdle(ctx)
			}
			if !errors.Is(waitErr, errClaudePTY) || time.Since(started) > 5*time.Second {
				t.Fatalf("wait %v after %v", waitErr, time.Since(started))
			}
			if err := session.Close(); err == nil {
				t.Fatal("a child that had to be killed closed cleanly")
			}
		})
	}
}

func TestClaudePTYBoundsCaptureAndSurvivesFloods(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	session, err := startFakeClaude(t, ctx, fakeClaudeOptions{mode: "flood", limit: 64 << 10})
	if err != nil {
		t.Fatal(err)
	}
	defer session.Destroy()
	if err := session.WaitFor(ctx, []byte("NEVER-PRINTED")); !errors.Is(err, errClaudePTY) {
		t.Fatalf("flood wait %v", err)
	}
	if err := session.Close(); err == nil {
		t.Fatal("overflowed session closed cleanly")
	}
	session.mu.Lock()
	size := len(session.output)
	session.mu.Unlock()
	if size > 64<<10 {
		t.Fatalf("capture grew to %d bytes", size)
	}
}

func TestClaudePTYChildCrashAndForbiddenOutputFailFast(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"crash", "forbidden"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			session, err := startFakeClaude(t, ctx, fakeClaudeOptions{mode: mode})
			if err != nil {
				t.Fatal(err)
			}
			defer session.Destroy()
			started := time.Now()
			var waitErr error
			if mode == "crash" {
				if err := session.WaitIdle(ctx); err != nil {
					t.Fatalf("idle: %v", err)
				}
				if err := session.TypeLine(ctx, "hello"); err != nil {
					t.Fatalf("type: %v", err)
				}
				waitErr = session.WaitFor(ctx, []byte("NEVER-PRINTED"))
			} else {
				waitErr = session.WaitIdle(ctx)
			}
			if !errors.Is(waitErr, errClaudePTY) || time.Since(started) > 5*time.Second {
				t.Fatalf("wait %v after %v", waitErr, time.Since(started))
			}
			if err := session.Close(); err == nil {
				t.Fatal("crashed or forbidden child closed cleanly")
			}
		})
	}
}

func TestClaudePTYApprovesOnlyOneArmedWorkspaceAction(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		mode  string
		armed bool
	}{{"double-permission", true}, {"scenario-permission", false}} {
		t.Run(fmt.Sprintf("%s-armed-%v", c.mode, c.armed), func(t *testing.T) {
			t.Parallel()
			workspace := t.TempDir()
			writeFixture(t, workspace, "ffeeddccbbaa998877665544")
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			session, err := startFakeClaude(t, ctx, fakeClaudeOptions{mode: c.mode, workspace: workspace})
			if err != nil {
				t.Fatal(err)
			}
			defer session.Destroy()
			if err := session.WaitIdle(ctx); err != nil {
				t.Fatal(err)
			}
			if c.armed {
				session.AllowApproval(gatewayFixtureName)
			}
			if err := session.TypeLine(ctx, gatewayToolPrompt); err != nil {
				t.Fatal(err)
			}
			if err := session.WaitFor(ctx, []byte("ffeeddccbbaa998877665544")); !errors.Is(err, errClaudePTY) {
				t.Fatalf("unapproved or second permission prompt was answered: %v", err)
			}
			want := 0
			if c.armed {
				want = 1
			}
			if session.Approvals() != want {
				t.Fatalf("approvals %d, want %d", session.Approvals(), want)
			}
			_ = session.Close()
		})
	}
}

func TestClaudePTYCancellationKillsTheWholeProcessGroup(t *testing.T) {
	t.Parallel()
	workspace := t.TempDir()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	runContext, stop := context.WithCancel(ctx)
	session, err := startFakeClaude(t, runContext, fakeClaudeOptions{mode: "grandchild", workspace: workspace})
	if err != nil {
		t.Fatal(err)
	}
	defer session.Destroy()
	if err := session.WaitFor(ctx, []byte("GRANDCHILD READY")); err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(filepath.Join(workspace, "grandchild.pid"))
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(string(body))
	if err != nil || pid <= 1 {
		t.Fatalf("pid %q", body)
	}
	stop()
	if err := session.Close(); err == nil {
		t.Fatal("canceled session closed cleanly")
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		err := syscall.Kill(pid, 0)
		if errors.Is(err, syscall.ESRCH) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("grandchild %d survived process-group cleanup: %v", pid, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

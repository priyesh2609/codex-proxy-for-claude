//go:build darwin || linux

package phase0

import (
	"bufio"
	"bytes"
	"codex-proxy-for-claude/internal/clientkeys"
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestProbeRunGuardianRegistrationFailureNeverReleasesKey(t *testing.T) {
	dir := t.TempDir()
	binary := filepath.Join(dir, "phase0-capture")
	build := exec.Command("go", "build", "-o", binary, "./cmd/phase0-capture")
	build.Dir = "../.."
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build: %v %s", err, output)
	}
	if os.WriteFile(filepath.Join(dir, "claude"), []byte("#!/bin/sh\n: > ran\n"), 0700) != nil {
		t.Fatal("fake Claude")
	}
	for _, mode := range []string{"before-register", "before-ack"} {
		t.Run(mode, func(t *testing.T) {
			er, ew, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			defer er.Close()
			defer ew.Close()
			ar, aw, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			defer ar.Close()
			defer aw.Close()
			pid := make(chan int, 1)
			if mode == "before-register" {
				er.Close()
				aw.Close()
			} else {
				go func() {
					line, e := bufio.NewReader(er).ReadString('\n')
					if e != nil {
						pid <- 0
						return
					}
					fields := strings.Fields(line)
					if len(fields) != 2 {
						pid <- 0
						return
					}
					n, _ := strconv.Atoi(fields[1])
					pid <- n
					aw.Write([]byte("no\n"))
					aw.Close()
				}()
			}
			key := &clientkeys.IssuedSecret{Bytes: []byte("cdx_" + strings.Repeat("A", 32))}
			alias := key.Bytes
			env, err := closedEnvironment([]string{"PATH=" + dir + ":/usr/bin:/bin", "HOME=" + dir}, "http://127.0.0.1:11001/anthropic", "native")
			if err != nil {
				t.Fatal(err)
			}
			out, err := runOwnedProcess(context.Background(), processOptions{Path: binary, Env: env, Dir: dir, PTY: true, Timeout: time.Second, Supervisor: &probeSupervisor{events: ew, acks: ar}, Drive: func(context.Context, io.Writer, *ownedOutput) error { return nil }}, key)
			if out != nil {
				out.Destroy()
			}
			if err == nil {
				t.Fatal("registration failure accepted")
			}
			if _, err := os.Stat(filepath.Join(dir, "ran")); !os.IsNotExist(err) {
				t.Fatal("key reached Claude before registration ACK")
			}
			for _, b := range alias {
				if b != 0 {
					t.Fatal("key survives failed registration")
				}
			}
			if mode == "before-ack" {
				n := <-pid
				if n <= 1 || syscall.Kill(-n, 0) != syscall.ESRCH {
					t.Fatal("guardian survives rejected registration")
				}
			}
		})
	}
}

func TestProbeRunGuardianRegistersBeforeKeyAndDeregistersAfterWait(t *testing.T) {
	dir := t.TempDir()
	binary := filepath.Join(dir, "phase0-capture")
	build := exec.Command("go", "build", "-o", binary, "./cmd/phase0-capture")
	build.Dir = "../.."
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build guardian fixture: %v %s", err, output)
	}
	if os.WriteFile(filepath.Join(dir, "claude"), []byte("#!/bin/sh\n: > ran\nprintf ready\nread reply\ntest \"$reply\" = fixture\n"), 0700) != nil {
		t.Fatal("fake Claude")
	}
	eventRead, eventWrite, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer eventRead.Close()
	defer eventWrite.Close()
	ackRead, ackWrite, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer ackRead.Close()
	defer ackWrite.Close()
	supervisor := &probeSupervisor{events: eventWrite, acks: ackRead}
	protocol := make(chan error, 1)
	go func() {
		eventRead.SetReadDeadline(time.Now().Add(5 * time.Second))
		r := bufio.NewReader(eventRead)
		for _, verb := range []string{"register", "close", "done"} {
			line, err := r.ReadString('\n')
			if err != nil {
				protocol <- err
				return
			}
			fields := strings.Fields(line)
			if len(fields) != 2 || fields[0] != verb {
				protocol <- ErrProbeRejected
				return
			}
			pid, err := strconv.Atoi(fields[1])
			if err != nil {
				protocol <- err
				return
			}
			if verb == "register" {
				if group, err := syscall.Getpgid(pid); err != nil || group != pid {
					protocol <- ErrProbeRejected
					return
				}
				time.Sleep(30 * time.Millisecond)
				if _, err = os.Stat(filepath.Join(dir, "ran")); !os.IsNotExist(err) {
					protocol <- ErrProbeRejected
					return
				}
			}
			if verb == "done" && syscall.Kill(-pid, 0) != syscall.ESRCH {
				protocol <- ErrProbeRejected
				return
			}
			if _, err = ackWrite.Write([]byte("ok\n")); err != nil {
				protocol <- err
				return
			}
		}
		protocol <- nil
	}()
	key := &clientkeys.IssuedSecret{Bytes: []byte("cdx_" + strings.Repeat("A", 32))}
	env, err := closedEnvironment([]string{"PATH=" + dir + ":/usr/bin:/bin", "HOME=" + dir}, "http://127.0.0.1:11001/anthropic", "native")
	if err != nil {
		t.Fatal(err)
	}
	output, err := runOwnedProcess(context.Background(), processOptions{Path: binary, Env: env, Dir: dir, PTY: true, Timeout: 5 * time.Second, Supervisor: supervisor, Drive: func(ctx context.Context, w io.Writer, out *ownedOutput) error {
		for {
			out.mu.Lock()
			ready := bytes.Contains(out.bytes, []byte("ready"))
			out.mu.Unlock()
			if ready {
				_, err := io.WriteString(w, "fixture\n")
				return err
			}
			select {
			case <-ctx.Done():
				return ErrProbeRejected
			case <-time.After(time.Millisecond):
			}
		}
	}}, key)
	if output != nil {
		defer output.Destroy()
	}
	if err != nil {
		t.Fatalf("guardian lifecycle failed: %v", err)
	}
	if err = <-protocol; err != nil {
		t.Fatal("registration/key/wait protocol failed")
	}
}

func TestProbeRunPTYSecretPipeAndDestruction(t *testing.T) {
	key := &clientkeys.IssuedSecret{Bytes: []byte("cdx_" + strings.Repeat("A", 32))}
	alias := key.Bytes
	o := processOptions{Path: "/bin/sh", Args: []string{"-c", "test -t 0 && test -t 1 && value=$(dd bs=36 count=1 <&3 2>/dev/null) && test \"${#value}\" -eq 36 && printf ready && read reply && test \"$reply\" = fixture"}, Timeout: 2 * time.Second, PTY: true, Drive: func(ctx context.Context, w io.Writer, out *ownedOutput) error {
		for {
			out.mu.Lock()
			ready := strings.Contains(string(out.bytes), "ready")
			out.mu.Unlock()
			if ready {
				_, err := io.WriteString(w, "fixture\n")
				return err
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(time.Millisecond):
			}
		}
	}}
	out, err := runOwnedProcess(context.Background(), o, key)
	if err != nil {
		t.Fatalf("PTY secret launcher failed: %v", err)
	}
	defer out.Destroy()
	if len(key.Bytes) != 0 {
		t.Fatal("key ownership not destroyed")
	}
	for _, b := range alias {
		if b != 0 {
			t.Fatal("key bytes survived transfer")
		}
	}
}

func TestProbeRunBoundedUnixPTY(t *testing.T) {
	master, slave, err := openProbePTY()
	if err != nil {
		t.Fatalf("PTY allocation failed: %v", err)
	}
	defer master.Close()
	defer slave.Close()
	cmd := exec.Command("/bin/sh", "-c", "test -t 0 && test -t 1 && printf pty-ready && read value && test \"$value\" = fixture")
	cmd.Stdin, cmd.Stdout, cmd.Stderr = slave, slave, slave
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 0}
	if err = cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) })
	slave.Close()
	ready := make(chan string, 1)
	go func() { b := make([]byte, 64); n, _ := master.Read(b); ready <- string(b[:n]) }()
	select {
	case text := <-ready:
		if !strings.Contains(text, "pty-ready") {
			t.Fatal("PTY child not interactive")
		}
	case <-time.After(time.Second):
		t.Fatal("PTY child timed out")
	}
	if _, err = io.WriteString(master, "fixture\n"); err != nil {
		t.Fatal(err)
	}
	// A PTY must be drained until EOF while the child is reaped; Darwin can
	// otherwise leave exit blocked behind the terminal output queue.
	drained := make(chan struct{})
	go func() { _, _ = io.Copy(io.Discard, master); close(drained) }()
	waited := make(chan error, 1)
	go func() { waited <- cmd.Wait() }()
	select {
	case err = <-waited:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		master.Close()
		_ = cmd.Process.Kill()
		t.Fatal("PTY child did not reap")
	}
	master.Close()
	select {
	case <-drained:
	case <-time.After(time.Second):
		t.Fatal("PTY reader did not join")
	}
}

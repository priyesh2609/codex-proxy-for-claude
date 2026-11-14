//go:build darwin || linux

package security

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

func TestSIGQUITCancelsRootAndStopsExactlyOnce(t *testing.T) {
	if os.Getenv("QUIT_HELPER") == "1" {
		if c := Bootstrap(); c != "" {
			fmt.Fprintln(os.Stderr, c)
			os.Exit(8)
		}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		var count atomic.Int32
		var canceled atomic.Int32
		entered, release := make(chan struct{}), make(chan struct{})
		stop := InstallSIGQUIT(cancel, func(code string) {
			if code != "signal_quit" {
				os.Exit(9)
			}
			count.Add(1)
			close(entered)
			<-release
		})
		secret := []byte(os.Getenv("PRIVACY_CANARY"))
		resident, finished := make(chan struct{}), make(chan struct{})
		go func() {
			defer close(finished)
			close(resident)
			<-ctx.Done()
			runtime.KeepAlive(secret)
			canceled.Add(1)
		}()
		<-resident
		if err := syscall.Kill(os.Getpid(), syscall.SIGQUIT); err != nil {
			os.Exit(12)
		}
		<-entered
		close(release)
		select {
		case <-ctx.Done():
		case <-time.After(3 * time.Second):
			os.Exit(10)
		}
		// Keep interception active after cancellation until explicit stop joins it.
		if err := syscall.Kill(os.Getpid(), syscall.SIGQUIT); err != nil {
			os.Exit(12)
		}
		<-finished
		var stops sync.WaitGroup
		for i := 0; i < 8; i++ {
			stops.Add(1)
			go func() { defer stops.Done(); stop() }()
		}
		stops.Wait()
		if count.Load() != 1 || canceled.Load() != 1 {
			os.Exit(11)
		}
		fmt.Fprintln(os.Stdout, "signal_quit")
		os.Exit(0)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestSIGQUITCancelsRootAndStopsExactlyOnce$", "argv-canary")
	cmd.Env = append(os.Environ(), "QUIT_HELPER=1", "GOTRACEBACK=all", "PRIVACY_CANARY=private-canary")
	cmd.Dir = t.TempDir()
	out, err := cmd.CombinedOutput()
	if err != nil || string(out) != "signal_quit\n" {
		t.Fatalf("signal helper: %v %q", err, out)
	}
}

func TestSIGQUITStopJoinsInFlightEmitter(t *testing.T) {
	// Keep a second registration while this test exercises Stop, so the test
	// process can never regain the runtime stack action during the signal send.
	guard := make(chan os.Signal, 1)
	signal.Notify(guard, syscall.SIGQUIT)
	defer signal.Stop(guard)
	entered, release, stopped := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var unblock sync.Once
	stop := InstallSIGQUIT(func() {}, func(string) { close(entered); <-release })
	defer func() { unblock.Do(func() { close(release) }); stop() }()
	if err := syscall.Kill(os.Getpid(), syscall.SIGQUIT); err != nil {
		t.Fatal(err)
	}
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("signal was not delivered")
	}
	go func() { stop(); close(stopped) }()
	select {
	case <-stopped:
		t.Fatal("stop returned before emitter exited")
	case <-time.After(20 * time.Millisecond):
	}
	unblock.Do(func() { close(release) })
	select {
	case <-stopped:
	case <-time.After(3 * time.Second):
		t.Fatal("stop did not join")
	}
}

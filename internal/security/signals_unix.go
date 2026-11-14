//go:build darwin || linux

package security

import (
	"context"
	"os"
	"os/signal"
	"sync"
	"syscall"
)

// InstallSIGQUIT intercepts quits through cancellation and until stop is called.
// Call stop only after sensitive work exits; it unregisters and joins the guard.
func InstallSIGQUIT(cancel context.CancelFunc, emit func(string)) func() {
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGQUIT)
	done := make(chan struct{})
	exited := make(chan struct{})
	go func() {
		defer close(exited)
		emitted := false
		for {
			select {
			case <-signals:
				if !emitted {
					emitted = true
					emit("signal_quit")
					cancel()
				}
			case <-done:
				return
			}
		}
	}()
	var once sync.Once
	return func() { once.Do(func() { signal.Stop(signals); close(done); <-exited }) }
}

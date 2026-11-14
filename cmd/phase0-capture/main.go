package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"codex-proxy-for-claude/internal/phase0"
	"codex-proxy-for-claude/internal/security"
)

func main() {
	if failure := security.Bootstrap(); failure != "" {
		fmt.Fprintln(os.Stderr, failure)
		os.Exit(1)
	}
	ctx, stopSignals := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	stopQuit := security.InstallSIGQUIT(stopSignals, func(code string) { fmt.Fprintln(os.Stderr, code) })
	code := phase0.RunCLI(ctx, os.Args[1:], os.Stdout, os.Stderr)
	stopQuit()
	stopSignals()
	os.Exit(code)
}

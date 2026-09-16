package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"codex-proxy-for-claude/internal/phase0"
)

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	os.Exit(phase0.RunCLI(ctx, os.Args[1:], os.Stdout, os.Stderr))
}

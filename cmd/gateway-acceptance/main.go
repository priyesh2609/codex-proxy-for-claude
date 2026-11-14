// Command gateway-acceptance is the sanitizer and live-evidence lifecycle tool
// of the isolated gateway acceptance run. It never performs inference, reads
// no credential, and prints only closed one-line codes:
//
//	gateway-acceptance sanitize-test-output
//	gateway-acceptance live-evidence verify --stage <stage>
//	gateway-acceptance live-evidence append --stage <stage> --dest docs/PHASE0-GO-NO-GO.md
//	gateway-acceptance live-evidence rollback-append --stage <stage> --dest docs/PHASE0-GO-NO-GO.md
//	gateway-acceptance live-evidence abandon --stage <stage>
//	gateway-acceptance live-evidence finalize --stage <stage> --evidence-commit <sha>
package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"

	"codex-proxy-for-claude/internal/acceptance"
	"codex-proxy-for-claude/internal/security"
)

func main() {
	if failure := security.Bootstrap(); failure != "" {
		fmt.Fprintln(os.Stderr, failure)
		os.Exit(1)
	}
	ctx, stopSignals := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	stopQuit := security.InstallSIGQUIT(stopSignals, func(code string) { fmt.Fprintln(os.Stdout, code) })
	code := security.PanicBoundary(os.Stdout, func() int { return run(ctx, os.Args[1:], os.Stdin, os.Stdout) })
	stopQuit()
	stopSignals()
	os.Exit(code)
}

// run dispatches the closed subcommand grammar. The sanitizer is the only
// reader of stdin; nothing it reads is echoed or persisted.
func run(ctx context.Context, args []string, stdin io.Reader, stdout io.Writer) int {
	switch {
	case len(args) == 1 && args[0] == "sanitize-test-output":
		return acceptance.SanitizeTestOutput(ctx, stdin, stdout)
	case len(args) >= 2 && args[0] == "live-evidence":
		return acceptance.RunLiveEvidenceCLI(ctx, args[1:], stdout)
	default:
		fmt.Fprintln(stdout, "invalid_grammar")
		return 2
	}
}

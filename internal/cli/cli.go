package cli

import (
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"time"

	"codex-proxy-for-claude/internal/config"
	"codex-proxy-for-claude/internal/health"
	"codex-proxy-for-claude/internal/httpserver"
	"codex-proxy-for-claude/internal/store"
)

const binaryName = "codex-proxy"

var futureCommands = map[string]bool{
	"login":         true,
	"reauth":        true,
	"logout":        true,
	"keys":          true,
	"subscriptions": true,
	"usage":         true,
}

func Run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprintf(stderr, "usage: %s <serve|version>\n", binaryName)
		return 2
	}
	switch args[0] {
	case "version":
		fmt.Fprintf(stdout, "%s dev\n", binaryName)
		return 0
	case "serve":
		if err := serve(ctx); err != nil {
			fmt.Fprintf(stderr, "%s: %v\n", binaryName, err)
			return 1
		}
		return 0
	default:
		if futureCommands[args[0]] {
			fmt.Fprintf(stderr, "%s: not implemented\n", args[0])
			return 2
		}
		fmt.Fprintf(stderr, "%s: unknown command %q\n", binaryName, args[0])
		return 2
	}
}

func serve(ctx context.Context) error {
	configPath := envOrDefault("CONFIG_PATH", "./config.yaml")
	dataDir := envOrDefault("DATA_DIR", "./data")
	port := envOrDefault("PORT", "10001")
	cfg, err := config.Load(configPath)
	if err != nil {
		return err
	}
	cfg, err = config.ApplyEnvironment(cfg, os.LookupEnv)
	if err != nil {
		return err
	}
	database, err := store.Open(dataDir)
	if err != nil {
		return err
	}
	defer database.Close()
	listener, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", port))
	if err != nil {
		return fmt.Errorf("listen: %w", err)
	}
	return httpserver.Serve(ctx, listener, httpserver.NewHandler(health.NewRegistry(), cfg.Settings.MaxRequestBody), 10*time.Second)
}

func envOrDefault(name, fallback string) string {
	if value := os.Getenv(name); value != "" {
		return value
	}
	return fallback
}

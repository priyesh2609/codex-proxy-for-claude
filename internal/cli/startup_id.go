package cli

import "codex-proxy-for-claude/internal/phase0"

func writeStartupID(dataDir, path string) (string, error) {
	return phase0.PublishStartupID(dataDir, path)
}

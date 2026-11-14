package claudecli

import (
	"bytes"
	_ "embed"
	"errors"
	"strings"
)

var ErrCommand = errors.New("claude_command_rejected")

// The frozen fixture's filename still names the version it was first
// captured against; only its content is kept current with the installed
// --help surface (most recently 2.1.282, captured directly from the real
// binary), so it is kept in place rather than renamed to stay within the
// exact Task 3 staging allowlist. Update both this content and the pinned
// installed-version check below together whenever the local Claude Code
// build self-updates and the guard starts refusing to launch.
//
//go:embed testdata/help-2.1.273.txt
var expectedHelp []byte

func ValidateInstalled(command, environment []string, version, help []byte) error {
	if !bytes.Equal(version, []byte("2.1.282 (Claude Code)\n")) {
		return ErrCommand
	}
	return Validate(command, environment, help)
}

func Validate(command, environment []string, help []byte) error {
	if len(command) != 1 || command[0] != "claude" || !bytes.Equal(help, expectedHelp) {
		return ErrCommand
	}
	for _, entry := range environment {
		key, _, ok := strings.Cut(entry, "=")
		if !ok {
			return ErrCommand
		}
		switch key {
		case "ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN", "ANTHROPIC_BASE_URL", "ANTHROPIC_CUSTOM_HEADERS":
			return ErrCommand
		}
	}
	return nil
}

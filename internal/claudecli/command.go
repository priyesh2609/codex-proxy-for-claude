package claudecli

import (
	"bytes"
	"errors"
	"regexp"
	"strings"
)

var ErrCommand = errors.New("claude_command_rejected")

// Claude Code self-updates every day or two, so no build is pinned (spec
// amendment S116). What the closed launcher depends on is checked instead:
// it starts plain interactive `claude --setting-sources project,local
// --strict-mcp-config --permission-mode manual`, so the installed --help must
// still be Claude Code's and still offer those options and the manual mode.
// Example: 2.1.316 adds new options and rewords others, and is accepted; a
// build that dropped --strict-mcp-config is refused before any live child is
// launched. Each option must have its own entry: 2.1.316's --help also names
// --strict-mcp-config inside --restricted's description, which must not
// count. testdata/help-2.1.273.txt is only a test fixture now.
var requiredOptions = []string{"--setting-sources", "--strict-mcp-config", "--permission-mode"}

// optionEntry matches the first line of one option's help entry: two
// spaces, an optional short form, then the long option.
var optionEntry = regexp.MustCompile(`^ {2}(?:-[A-Za-z0-9], )?(--[a-z0-9][a-z0-9-]*)(?:[ ,<=]|$)`)

// helpEntries maps each long option to its entry: its own line plus the more
// deeply indented description lines under it.
func helpEntries(help []byte) map[string][]byte {
	entries := map[string][]byte{}
	current := ""
	for _, line := range bytes.Split(help, []byte("\n")) {
		if m := optionEntry.FindSubmatch(line); m != nil {
			current = string(m[1])
			entries[current] = append(entries[current], line...)
			continue
		}
		if current != "" && bytes.HasPrefix(line, []byte("   ")) {
			entries[current] = append(append(entries[current], '\n'), line...)
			continue
		}
		current = ""
	}
	return entries
}

// choices returns the "(choices: ...)" list of one help entry, or nil.
func choices(entry []byte) []byte {
	start := bytes.Index(entry, []byte("(choices:"))
	if start < 0 {
		return nil
	}
	end := bytes.IndexByte(entry[start:], ')')
	if end < 0 {
		return nil
	}
	return entry[start : start+end]
}

var installedVersion = regexp.MustCompile(`^([0-9]{1,4}\.[0-9]{1,4}\.[0-9]{1,6}) \(Claude Code\)\n$`)

// InstalledVersion returns the X.Y.Z build from `claude --version` output,
// which must be exactly "X.Y.Z (Claude Code)\n".
func InstalledVersion(version []byte) (string, bool) {
	m := installedVersion.FindSubmatch(version)
	if m == nil {
		return "", false
	}
	return string(m[1]), true
}

func ValidateInstalled(command, environment []string, version, help []byte) error {
	if _, ok := InstalledVersion(version); !ok {
		return ErrCommand
	}
	return Validate(command, environment, help)
}

func Validate(command, environment []string, help []byte) error {
	if len(command) != 1 || command[0] != "claude" || !bytes.HasPrefix(help, []byte("Usage: claude ")) {
		return ErrCommand
	}
	entries := helpEntries(help)
	for _, option := range requiredOptions {
		if _, ok := entries[option]; !ok {
			return ErrCommand
		}
	}
	if !bytes.Contains(choices(entries["--permission-mode"]), []byte(`"manual"`)) {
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

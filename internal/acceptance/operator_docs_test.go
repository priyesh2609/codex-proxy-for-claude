package acceptance

import (
	"os"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

	"codex-proxy-for-claude/internal/config"
)

// operatorDocs are the operator-facing documents whose commands, paths, and
// claims are frozen against automatic settings mutation and live-test misuse.
var operatorDocs = []string{
	"../../README.md",
	"../../docs/OPERATIONS.md",
	"../../docs/DEFERRED.md",
	"README.md",
}

// docLine is one line of a Markdown document with its enclosing heading and
// whether it sits inside a fenced code block.
type docLine struct {
	text    string
	heading string
	code    bool
	// intro is the prose paragraph that introduces a code block.
	intro string
}

func readDoc(t *testing.T, path string) (string, []docLine) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var lines []docLine
	heading, fenced := "", false
	paragraph, intro := "", ""
	for _, line := range strings.Split(string(raw), "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "```") {
			if !fenced {
				intro = paragraph
			}
			fenced = !fenced
			continue
		}
		if !fenced {
			if trimmed == "" {
				if paragraph != "" {
					paragraph += "\n"
				}
			} else {
				if strings.HasSuffix(paragraph, "\n") {
					paragraph = ""
				}
				paragraph += " " + trimmed
			}
		}
		if !fenced && strings.HasPrefix(line, "#") {
			heading = strings.TrimSpace(strings.TrimLeft(line, "#"))
		}
		lines = append(lines, docLine{text: line, heading: heading, code: fenced, intro: intro})
	}
	if fenced {
		t.Fatalf("%s: unterminated code fence", path)
	}
	return string(raw), lines
}

// proseBlocks joins consecutive non-code, nonblank lines into paragraphs,
// list items, and table rows.
func proseBlocks(lines []docLine) []string {
	var blocks []string
	var current []string
	flush := func() {
		if len(current) > 0 {
			blocks = append(blocks, strings.Join(current, " "))
			current = nil
		}
	}
	for _, line := range lines {
		trimmed := strings.TrimSpace(line.text)
		switch {
		case line.code || trimmed == "":
			flush()
		case strings.HasPrefix(trimmed, "- ") || strings.HasPrefix(trimmed, "|") || regexp.MustCompile(`^\d+\. `).MatchString(trimmed):
			flush()
			current = append(current, trimmed)
		default:
			current = append(current, trimmed)
		}
	}
	flush()
	return blocks
}

// commandLines returns code-block lines with shell continuations joined.
func commandLines(lines []docLine) []docLine {
	var out []docLine
	var pending *docLine
	for _, line := range lines {
		if !line.code {
			if pending != nil {
				out = append(out, *pending)
				pending = nil
			}
			continue
		}
		text := strings.TrimSpace(line.text)
		if pending != nil {
			pending.text += " " + strings.TrimSuffix(text, "\\")
		} else {
			copyLine := line
			copyLine.text = strings.TrimSuffix(text, "\\")
			pending = &copyLine
		}
		if !strings.HasSuffix(text, "\\") {
			out = append(out, *pending)
			pending = nil
		}
	}
	if pending != nil {
		out = append(out, *pending)
	}
	return out
}

func TestOperatorDocumentationContract(t *testing.T) {
	authOverride := regexp.MustCompile(`ANTHROPIC_(API_KEY|AUTH_TOKEN)`)
	negation := regexp.MustCompile(`(?i)\b(unset|never|remove|removed|must remain|do not|don't|not|retired|forbid|forbidden|excluded|overrides?)\b`)
	settingsTouch := regexp.MustCompile(`\.claude/|settings\.json|claude-settings-preimage|claude config|defaults write`)
	settingsWrite := regexp.MustCompile(`(>>?|\btee\b|\bsed -i\b|\bmv\b|\bcp\b|\brm\b|\bchmod\b|\bln\b|\bjq\b)[^|]*\.claude`)
	liveMarker := regexp.MustCompile(`liveacceptance|CODEX_PROXY_ACCEPTANCE|CODEX_PROXY_PRO_DIAGNOSTIC|run-phase0|go test`)
	commandUse := regexp.MustCompile(`(?:^|\s)(?:\./bin/)?codex-proxy ([a-z-]+)`)
	knownCommands := []string{"serve", "version", "auth", "keys", "usage", "subscriptions", "data"}

	for _, path := range operatorDocs {
		_, lines := readDoc(t, path)
		// Never recommend an auth override: prose may name one only to forbid
		// or remove it, and a command may only unset it.
		for _, block := range proseBlocks(lines) {
			if authOverride.MatchString(block) && !negation.MatchString(block) {
				t.Errorf("%s recommends an Anthropic auth override: %q", path, block)
			}
		}
		for _, line := range commandLines(lines) {
			text := line.text
			if authOverride.MatchString(text) {
				for _, use := range authOverride.FindAllStringIndex(text, -1) {
					before := text[:use[0]]
					if !strings.HasSuffix(before, "-u ") && !strings.Contains(before, "unset ") {
						t.Errorf("%s command sets an Anthropic auth override: %q", path, text)
					}
				}
			}
			// Settings and preimage commands exist only in the separately
			// labeled manual procedure of the runbook; nothing writes Claude
			// settings through the shell.
			if settingsTouch.MatchString(text) && (path != "../../docs/OPERATIONS.md" || !strings.Contains(strings.ToLower(line.heading), "manual")) {
				t.Errorf("%s: settings command outside the manual procedure: %q", path, text)
			}
			if settingsWrite.MatchString(text) {
				t.Errorf("%s: shell command writes Claude settings: %q", path, text)
			}
			// Live acceptance never targets the normal port. The only
			// exception is a recorded invocation of an already consumed run,
			// kept verbatim in the acceptance README and introduced as
			// historical.
			historical := path == "README.md" && strings.Contains(strings.ToLower(line.intro), "historical")
			if strings.Contains(text, "10001") && liveMarker.MatchString(text) && !historical {
				t.Errorf("%s: live/acceptance command targets port 10001: %q", path, text)
			}
			if strings.Contains(text, "CODEX_PROXY_ACCEPTANCE_BASE_URL=") && !historical && !strings.Contains(text, "CODEX_PROXY_ACCEPTANCE_BASE_URL=http://127.0.0.1:11001") {
				t.Errorf("%s: acceptance root is not the isolated port: %q", path, text)
			}
			if strings.Contains(text, "make ") && liveMarker.MatchString(text) {
				t.Errorf("%s: Make is combined with a live run: %q", path, text)
			}
			for _, match := range commandUse.FindAllStringSubmatch(text, -1) {
				if !slices.Contains(knownCommands, match[1]) {
					t.Errorf("%s: unknown codex-proxy command %q in %q", path, match[1], text)
				}
			}
		}
	}

	readme, readmeLines := readDoc(t, "../../README.md")
	operations, operationLines := readDoc(t, "../../docs/OPERATIONS.md")
	// Phrases compare with emphasis removed and whitespace collapsed, so
	// line wrapping never hides or fakes a required statement.
	normalize := func(s string) string {
		return strings.Join(strings.Fields(strings.ReplaceAll(s, "**", "")), " ")
	}
	require := func(name, doc string, phrases ...string) {
		t.Helper()
		doc = normalize(doc)
		for _, phrase := range phrases {
			if !strings.Contains(doc, normalize(phrase)) {
				t.Errorf("%s is missing %q", name, phrase)
			}
		}
	}
	require("README.md", readme,
		// Claude Code configuration contract (spec 6.1, amendment A1).
		"ANTHROPIC_BASE_URL=http://127.0.0.1:10001/anthropic",
		"ANTHROPIC_CUSTOM_HEADERS=X-Codex-Proxy-Key: cdx_...",
		"CLAUDE_CODE_ENABLE_GATEWAY_MODEL_DISCOVERY=1",
		"`/model <alias>`", "Claude Code's own login interface", "make run",
		// Behavior the operator can observe.
		"data_dir_busy", "data_dir_lock_unavailable", ".codex-proxy.lock",
		"signature_key_conflict", "X-Claude-Code-Agent-Id", "handoff.enabled",
		"invalid x-claude-code-session-id", "legacy_thinking_provenance_unavailable",
		"start a fresh conversation", "2026-10-31", "2.1.282", "startup_id",
		"local-only", "active-oauth", "CACHE_HIT_RATIO", "fixed 30s per-write deadline",
		"not applicable", "globally sorted by ID", "forward-only",
		"zero Enterprise-bearing inference", "127.0.0.1:11001",
	)
	require("docs/OPERATIONS.md", operations,
		"./bin/codex-proxy data backup --data-dir '<absolute-data-dir>' --output '<absolute-new-backup-dir>'",
		"./bin/codex-proxy data restore --backup '<absolute-backup-dir>' --data-dir '<absolute-empty-target-dir>'",
		"invalid_grammar", "unsafe_path_or_manifest", "io_or_fsync_failure", "preflight_unavailable",
		"/usr/sbin/lsof", "migration 12 preflight rejected legacy rows", "/anthropic/api/hello",
		"Upgrade to schema 12", "start a fresh conversation", "settings_writer_active",
	)

	// The manual migration and rollback must exist, be labeled, and carry the
	// exact offline helper grammar; the helper never appears elsewhere.
	manual := map[string]bool{}
	for _, line := range commandLines(operationLines) {
		if !strings.HasPrefix(line.heading, "Manual Claude Code settings migration and rollback") {
			continue
		}
		manual[line.text] = true
	}
	for _, want := range []string{
		"scripts/claude-settings-preimage.sh capture --settings '<absolute-claude-settings-file>' --backup '<absolute-new-settings-backup-dir>' --offline",
		"scripts/claude-settings-preimage.sh abandon-capture --backup '<absolute-new-settings-backup-dir>'",
		"scripts/claude-settings-preimage.sh verify --backup '<absolute-settings-backup-dir>'",
		"scripts/claude-settings-preimage.sh seal-current --settings '<absolute-claude-settings-file>' --backup '<absolute-settings-backup-dir>' --offline",
		"scripts/claude-settings-preimage.sh restore --backup '<absolute-settings-backup-dir>' --settings '<absolute-claude-settings-file>' --offline",
	} {
		if !manual[want] {
			t.Errorf("manual settings procedure is missing %q", want)
		}
	}

	// The README configuration table names every YAML key the strict schema
	// accepts, and nothing else.
	documented := map[string]bool{}
	inTable := false
	for _, line := range readmeLines {
		text := strings.TrimSpace(line.text)
		if line.heading != "Configuration" {
			continue
		}
		if strings.HasPrefix(text, "| Key |") {
			inTable = true
			continue
		}
		if inTable && !strings.HasPrefix(text, "|") {
			inTable = false
		}
		if !inTable || strings.HasPrefix(text, "|---") {
			continue
		}
		cells := strings.Split(text, "|")
		if len(cells) < 3 {
			continue
		}
		documented[strings.Trim(strings.TrimSpace(cells[1]), "`")] = true
	}
	accepted := map[string]bool{}
	yamlKeys(reflect.TypeOf(config.Config{}), "", accepted)
	for key := range accepted {
		if !documented[key] {
			t.Errorf("README configuration table omits accepted key %s", key)
		}
	}
	for key := range documented {
		if !accepted[key] {
			t.Errorf("README configuration table documents unknown key %s", key)
		}
	}

	// The route table names every served route and the verification table
	// every hermetic Make target.
	for _, route := range []string{
		"`POST /anthropic/v1/messages`", "`POST /anthropic/v1/messages/count_tokens`",
		"`GET /anthropic/v1/models`", "`GET /anthropic/v1/models/{model}`",
		"`POST /s/{subscription}/anthropic/v1/messages`", "`POST /s/{subscription}/anthropic/v1/messages/count_tokens`",
		"`GET /s/{subscription}/anthropic/v1/models`", "`GET /s/{subscription}/anthropic/v1/models/{model}`",
		"`GET /health`", "`GET /ready`", "`GET /providers/auth`",
	} {
		require("README.md route table", readme, "| "+route+" |")
	}
	for _, target := range []string{"fmt-check", "vet", "test", "test-race", "test-repeat", "test-leaks", "test-migrations", "test-fixtures", "secret-scan", "verify"} {
		require("README.md verification table", readme, "| `make "+target+"` |")
	}
}

// yamlKeys lists dotted YAML keys: struct containers recurse without a row
// of their own, slices become `name[]`, string maps `name.<name>`, and a
// struct with a custom scalar/list decoder is a leaf.
func yamlKeys(typ reflect.Type, prefix string, out map[string]bool) {
	for i := 0; i < typ.NumField(); i++ {
		field := typ.Field(i)
		tag := strings.Split(field.Tag.Get("yaml"), ",")[0]
		if tag == "" || tag == "-" {
			continue
		}
		key := tag
		if prefix != "" {
			key = prefix + "." + tag
		}
		kind := field.Type
		switch {
		case kind.Kind() == reflect.Slice && kind.Elem().Kind() == reflect.Struct:
			out[key] = true
			yamlKeys(kind.Elem(), key+"[]", out)
		case kind.Kind() == reflect.Map && kind.Elem().Kind() == reflect.Struct:
			out[key] = true
			yamlKeys(kind.Elem(), key+".<name>", out)
		case kind.Kind() == reflect.Struct && hasYAMLFields(kind):
			yamlKeys(kind, key, out)
		default:
			out[key] = true
		}
	}
}

func hasYAMLFields(typ reflect.Type) bool {
	for i := 0; i < typ.NumField(); i++ {
		if typ.Field(i).Tag.Get("yaml") != "" {
			return true
		}
	}
	return false
}

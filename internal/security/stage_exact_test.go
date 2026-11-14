package security_test

import (
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

func TestStageExactContract(t *testing.T) {
	t.Parallel()

	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(root, "scripts", "stage-exact.sh")
	info, err := os.Stat(script)
	if err != nil {
		t.Fatalf("stage-exact helper is required: %v", err)
	}
	if info.Mode()&0o111 == 0 {
		t.Fatalf("stage-exact helper is not executable: %s", script)
	}

	plan := readFrozenFile(t, filepath.Join(root, "docs", "superpowers", "plans", "2026-09-18-multi-provider-claude-codex-gateway.md"))
	for task, want := range taskFileAllowlists(t, plan) {
		if task == "4" {
			continue
		}
		got := runStageExact(t, root, "--print-task", task)
		if got != strings.Join(want, "\n")+"\n" {
			t.Fatalf("task %s staging map differs from its Files allowlist\nwant:\n%s\ngot:\n%s", task, strings.Join(want, "\n"), got)
		}
	}

	for _, bad := range [][]string{{"--task", "."}, {"--task", "../../outside"}, {"--task", "0", "extra"}} {
		command := exec.Command(script, bad...)
		command.Dir = root
		if output, err := command.CombinedOutput(); err == nil {
			t.Fatalf("stage-exact accepted invalid arguments %q: %s", bad, output)
		}
	}

	for task, want := range map[string][]string{
		"4-review-approve": {"docs/superpowers/reviews/2026-09-18-phase0-prelive-review.md", "docs/superpowers/reviews/2026-09-18-phase0-approvals.jsonl"},
		"4-review-reject":  {"docs/superpowers/reviews/2026-09-18-phase0-prelive-review.md"},
		"4":                {"internal/transition/compatibility/fixture-<sha256>.json", "internal/transition/compatibility/record-<sha256>.json", "internal/transition/compatibility/state.json", "docs/PHASE0-GO-NO-GO.md"},
	} {
		if got := runStageExact(t, root, "--print-task", task); got != strings.Join(want, "\n")+"\n" {
			t.Fatalf("task %s exact map mismatch: %q", task, got)
		}
	}
	unknown := exec.Command(script, "--print-task", "unknown")
	unknown.Dir = root
	if output, err := unknown.CombinedOutput(); err == nil {
		t.Fatalf("stage-exact accepted unknown print task: %s", output)
	}

	t.Run("rejects injected untracked path", func(t *testing.T) {
		tempRoot := stageExactRepository(t, root)
		makeTaskZeroChanges(t, tempRoot, root, "")
		if err := os.WriteFile(filepath.Join(tempRoot, "stale-cached-path"), []byte("not task owned\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		expectStageFailure(t, tempRoot, "--task", "0")
	})
	t.Run("rejects mapped directory", func(t *testing.T) {
		tempRoot := stageExactRepository(t, root)
		makeTaskZeroChanges(t, tempRoot, root, "")
		path := filepath.Join(tempRoot, "internal", "security", "frozen_inputs_test.go")
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(path, 0o700); err != nil {
			t.Fatal(err)
		}
		expectStageFailure(t, tempRoot, "--task", "0")
	})
}

func TestStageExactTaskFourArtifacts(t *testing.T) {
	sourceRoot := repositoryRoot(t)

	t.Run("stages the exact canonical artifact set", func(t *testing.T) {
		root := stageExactRepository(t, sourceRoot)
		want := writeTaskFourArtifacts(t, root, canonicalTaskFourRecord)

		runStageExact(t, root, "--task", "4")
		assertCachedPaths(t, root, want.paths)
	})

	stateCases := map[string]string{
		"wrong schema":     `{"fixture":"fixture-%s.json","record":"record-%s.json","schema":"arbitrary/v1","state":"epoch1"}` + "\n",
		"wrong state":      `{"fixture":"fixture-%s.json","record":"record-%s.json","schema":"codex-proxy/legacy-thinking-state/v1","state":"arbitrary"}` + "\n",
		"unknown key":      `{"extra":true,"fixture":"fixture-%s.json","record":"record-%s.json","schema":"codex-proxy/legacy-thinking-state/v1","state":"epoch1"}` + "\n",
		"duplicate key":    `{"fixture":"fixture-%[1]s.json","fixture":"fixture-%[1]s.json","record":"record-%[2]s.json","schema":"codex-proxy/legacy-thinking-state/v1","state":"epoch1"}` + "\n",
		"reordered keys":   `{"record":"record-%[2]s.json","fixture":"fixture-%[1]s.json","schema":"codex-proxy/legacy-thinking-state/v1","state":"epoch1"}` + "\n",
		"extra whitespace": `{ "fixture": "fixture-%s.json", "record": "record-%s.json", "schema": "codex-proxy/legacy-thinking-state/v1", "state": "epoch1" }` + "\n",
	}
	for name, stateFormat := range stateCases {
		t.Run("rejects state with "+name, func(t *testing.T) {
			root := stageExactRepository(t, sourceRoot)
			artifacts := writeTaskFourArtifacts(t, root, canonicalTaskFourRecord)
			writeTestFile(t, filepath.Join(root, taskFourStatePath), []byte(fmt.Sprintf(stateFormat, artifacts.fixtureSHA, artifacts.recordSHA)), 0o600)

			expectStageFailure(t, root, "--task", "4")
		})
	}

	recordCases := map[string]func(string) string{
		"fixture binding mismatch": func(string) string {
			return canonicalTaskFourRecord(strings.Repeat("b", 64))
		},
		"duplicate key": func(fixtureSHA string) string {
			return fmt.Sprintf(`{"claude_code_build":"claude-code/2.0.0","epoch":1,"native_model_ids":["claude-sonnet-4-5"],"not_after":"2026-10-31T23:59:59Z","probe_fixture_sha256":"%s","schema":"codex-proxy/legacy-thinking-compat/v1","schema":"codex-proxy/legacy-thinking-compat/v1"}`+"\n", fixtureSHA)
		},
		"unknown key": func(fixtureSHA string) string {
			return fmt.Sprintf(`{"claude_code_build":"claude-code/2.0.0","epoch":1,"extra":true,"native_model_ids":["claude-sonnet-4-5"],"not_after":"2026-10-31T23:59:59Z","probe_fixture_sha256":"%s","schema":"codex-proxy/legacy-thinking-compat/v1"}`+"\n", fixtureSHA)
		},
		"reordered keys": func(fixtureSHA string) string {
			return fmt.Sprintf(`{"schema":"codex-proxy/legacy-thinking-compat/v1","epoch":1,"claude_code_build":"claude-code/2.0.0","native_model_ids":["claude-sonnet-4-5"],"probe_fixture_sha256":"%s","not_after":"2026-10-31T23:59:59Z"}`+"\n", fixtureSHA)
		},
		"extra whitespace": func(fixtureSHA string) string {
			return fmt.Sprintf(`{ "claude_code_build": "claude-code/2.0.0", "epoch": 1, "native_model_ids": ["claude-sonnet-4-5"], "not_after": "2026-10-31T23:59:59Z", "probe_fixture_sha256": "%s", "schema": "codex-proxy/legacy-thinking-compat/v1" }`+"\n", fixtureSHA)
		},
		"wrong cutoff": func(fixtureSHA string) string {
			return fmt.Sprintf(`{"claude_code_build":"claude-code/2.0.0","epoch":1,"native_model_ids":["claude-sonnet-4-5"],"not_after":"2026-11-01T00:00:00Z","probe_fixture_sha256":"%s","schema":"codex-proxy/legacy-thinking-compat/v1"}`+"\n", fixtureSHA)
		},
		"wrong schema": func(fixtureSHA string) string {
			return fmt.Sprintf(`{"claude_code_build":"claude-code/2.0.0","epoch":1,"native_model_ids":["claude-sonnet-4-5"],"not_after":"2026-10-31T23:59:59Z","probe_fixture_sha256":"%s","schema":"arbitrary/v1"}`+"\n", fixtureSHA)
		},
		"wrong epoch": func(fixtureSHA string) string {
			return fmt.Sprintf(`{"claude_code_build":"claude-code/2.0.0","epoch":2,"native_model_ids":["claude-sonnet-4-5"],"not_after":"2026-10-31T23:59:59Z","probe_fixture_sha256":"%s","schema":"codex-proxy/legacy-thinking-compat/v1"}`+"\n", fixtureSHA)
		},
		"unrelated digest noise": func(string) string {
			return fmt.Sprintf(`{"claude_code_build":"claude-code/%s","epoch":1,"native_model_ids":["claude-sonnet-4-5"],"not_after":"2026-10-31T23:59:59Z","probe_fixture_sha256":"not-a-digest","schema":"codex-proxy/legacy-thinking-compat/v1"}`+"\n", strings.Repeat("c", 64))
		},
	}
	for name, buildRecord := range recordCases {
		t.Run("rejects record with "+name, func(t *testing.T) {
			root := stageExactRepository(t, sourceRoot)
			writeTaskFourArtifacts(t, root, buildRecord)

			expectStageFailure(t, root, "--task", "4")
		})
	}

	t.Run("rejects a fixture whose bytes do not match its filename", func(t *testing.T) {
		root := stageExactRepository(t, sourceRoot)
		artifacts := writeTaskFourArtifacts(t, root, canonicalTaskFourRecord)
		tamperedFixture := []byte(`{"claude_code_build":"claude-code/2.0.1","native_model_ids":["claude-sonnet-4-5"],"native_redacted_thinking_observed":false,"native_thinking_all_signed":true,"native_thinking_legacy_hex_observed":false,"native_unsigned_thinking_observed":false,"pro_codex_thinking_signed":true,"schema":"codex-proxy/legacy-thinking-probe/v1"}` + "\n")
		writeTestFile(t, filepath.Join(root, artifacts.paths[0]), tamperedFixture, 0o600)

		expectStageFailure(t, root, "--task", "4")
	})

	t.Run("rejects a record whose bytes do not match its filename", func(t *testing.T) {
		root := stageExactRepository(t, sourceRoot)
		artifacts := writeTaskFourArtifacts(t, root, canonicalTaskFourRecord)
		tamperedRecord := []byte(strings.Replace(canonicalTaskFourRecord(artifacts.fixtureSHA), "claude-code/2.0.0", "claude-code/2.0.1", 1))
		writeTestFile(t, filepath.Join(root, artifacts.paths[1]), tamperedRecord, 0o600)

		expectStageFailure(t, root, "--task", "4")
	})
}

func TestStageExactTaskFourUnstage(t *testing.T) {
	sourceRoot := repositoryRoot(t)

	t.Run("empty index succeeds without generated artifacts", func(t *testing.T) {
		root := stageExactRepository(t, sourceRoot)
		runStageExact(t, root, "--unstage-task", "4")
		assertCachedPaths(t, root, nil)
	})

	t.Run("exact full cached set is unstaged", func(t *testing.T) {
		root := stageExactRepository(t, sourceRoot)
		paths := writeTaskFourArtifacts(t, root, canonicalTaskFourRecord)
		runGit(t, root, append([]string{"add", "--"}, paths.paths...)...)

		runStageExact(t, root, "--unstage-task", "4")
		assertCachedPaths(t, root, nil)
	})

	t.Run("cached subset is rejected", func(t *testing.T) {
		root := stageExactRepository(t, sourceRoot)
		paths := writeTaskFourArtifacts(t, root, canonicalTaskFourRecord)
		runGit(t, root, append([]string{"add", "--"}, paths.paths[:len(paths.paths)-1]...)...)

		expectStageFailure(t, root, "--unstage-task", "4")
	})

	t.Run("cached superset is rejected", func(t *testing.T) {
		root := stageExactRepository(t, sourceRoot)
		paths := writeTaskFourArtifacts(t, root, canonicalTaskFourRecord)
		writeTestFile(t, filepath.Join(root, "outside-task-four"), []byte("outside\n"), 0o600)
		runGit(t, root, append([]string{"add", "--"}, append(paths.paths, "outside-task-four")...)...)

		expectStageFailure(t, root, "--unstage-task", "4")
	})
}

func TestStageExactOrdinaryAndFixModes(t *testing.T) {
	sourceRoot := repositoryRoot(t)

	t.Run("ordinary Task 0 stages the complete map", func(t *testing.T) {
		root := stageExactRepository(t, sourceRoot)
		want := makeTaskZeroChanges(t, root, sourceRoot, "")

		runStageExact(t, root, "--task", "0")
		assertCachedPaths(t, root, want)
	})

	t.Run("ordinary Task 0 rejects a proper subset", func(t *testing.T) {
		root := stageExactRepository(t, sourceRoot)
		makeTaskZeroChanges(t, root, sourceRoot, "docs/upstream/SHA256SUMS")

		expectStageFailure(t, root, "--task", "0")
	})

	t.Run("fix Task 0 accepts a nonempty subset", func(t *testing.T) {
		root := stageExactRepository(t, sourceRoot)
		appendTestFile(t, filepath.Join(root, "scripts", "stage-exact.sh"), []byte("\n# fix-mode test change\n"))

		runStageExact(t, root, "--task", "fix-0")
		assertCachedPaths(t, root, []string{"scripts/stage-exact.sh"})
	})

	t.Run("fix Task 0 rejects an outside path", func(t *testing.T) {
		root := stageExactRepository(t, sourceRoot)
		appendTestFile(t, filepath.Join(root, "scripts", "stage-exact.sh"), []byte("\n# fix-mode test change\n"))
		writeTestFile(t, filepath.Join(root, "outside-task-zero"), []byte("outside\n"), 0o600)

		expectStageFailure(t, root, "--task", "fix-0")
	})
}

const taskFourStatePath = "internal/transition/compatibility/state.json"

type taskFourArtifacts struct {
	paths      []string
	fixtureSHA string
	recordSHA  string
}

func writeTaskFourArtifacts(t *testing.T, root string, buildRecord func(string) string) taskFourArtifacts {
	t.Helper()
	fixture := []byte(`{"claude_code_build":"claude-code/2.0.0","native_model_ids":["claude-sonnet-4-5"],"native_redacted_thinking_observed":false,"native_thinking_all_signed":true,"native_thinking_legacy_hex_observed":false,"native_unsigned_thinking_observed":false,"pro_codex_thinking_signed":true,"schema":"codex-proxy/legacy-thinking-probe/v1"}` + "\n")
	fixtureSHA := sha256Hex(fixture)
	fixturePath := "internal/transition/compatibility/fixture-" + fixtureSHA + ".json"
	writeTestFile(t, filepath.Join(root, fixturePath), fixture, 0o600)

	record := []byte(buildRecord(fixtureSHA))
	recordSHA := sha256Hex(record)
	recordPath := "internal/transition/compatibility/record-" + recordSHA + ".json"
	writeTestFile(t, filepath.Join(root, recordPath), record, 0o600)

	state := []byte(fmt.Sprintf(`{"fixture":"fixture-%s.json","record":"record-%s.json","schema":"codex-proxy/legacy-thinking-state/v1","state":"epoch1"}`+"\n", fixtureSHA, recordSHA))
	writeTestFile(t, filepath.Join(root, taskFourStatePath), state, 0o600)
	writeTestFile(t, filepath.Join(root, "docs/PHASE0-GO-NO-GO.md"), []byte("# Sanitized Phase 0 evidence\n"), 0o600)

	return taskFourArtifacts{
		paths:      []string{fixturePath, recordPath, taskFourStatePath, "docs/PHASE0-GO-NO-GO.md"},
		fixtureSHA: fixtureSHA,
		recordSHA:  recordSHA,
	}
}

func canonicalTaskFourRecord(fixtureSHA string) string {
	return fmt.Sprintf(`{"claude_code_build":"claude-code/2.0.0","epoch":1,"native_model_ids":["claude-sonnet-4-5"],"not_after":"2026-10-31T23:59:59Z","probe_fixture_sha256":"%s","schema":"codex-proxy/legacy-thinking-compat/v1"}`+"\n", fixtureSHA)
}

func sha256Hex(contents []byte) string {
	return fmt.Sprintf("%x", sha256.Sum256(contents))
}

func repositoryRoot(t *testing.T) string {
	t.Helper()
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	return root
}

func stageExactRepository(t *testing.T, sourceRoot string) string {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	runGit(t, root, "init", "-q")
	runGit(t, root, "config", "user.email", "test@example.invalid")
	runGit(t, root, "config", "user.name", "stage-exact test")
	for _, path := range []string{
		"docs/superpowers/plans/2026-09-18-multi-provider-claude-codex-gateway.md",
		"scripts/stage-exact.sh",
	} {
		contents, err := os.ReadFile(filepath.Join(sourceRoot, path))
		if err != nil {
			t.Fatal(err)
		}
		mode := os.FileMode(0o600)
		if path == "scripts/stage-exact.sh" {
			mode = 0o700
		}
		writeTestFile(t, filepath.Join(root, path), contents, mode)
	}
	runGit(t, root, "add", "--", "docs/superpowers/plans/2026-09-18-multi-provider-claude-codex-gateway.md", "scripts/stage-exact.sh")
	runGit(t, root, "commit", "-qm", "frozen staging baseline")
	return root
}

func makeTaskZeroChanges(t *testing.T, root, sourceRoot, omit string) []string {
	t.Helper()
	allowlist := taskFileAllowlists(t, readFrozenFile(t, filepath.Join(sourceRoot, "docs", "superpowers", "plans", "2026-09-18-multi-provider-claude-codex-gateway.md")))["0"]
	changed := make([]string, 0, len(allowlist))
	for _, path := range allowlist {
		if path == omit {
			continue
		}
		switch path {
		case "docs/superpowers/plans/2026-09-18-multi-provider-claude-codex-gateway.md":
			if err := os.Chmod(filepath.Join(root, path), 0o700); err != nil {
				t.Fatal(err)
			}
		case "scripts/stage-exact.sh":
			appendTestFile(t, filepath.Join(root, path), []byte("\n# ordinary-mode test change\n"))
		default:
			contents, err := os.ReadFile(filepath.Join(sourceRoot, path))
			if err != nil {
				t.Fatal(err)
			}
			writeTestFile(t, filepath.Join(root, path), contents, 0o600)
		}
		changed = append(changed, path)
	}
	return changed
}

func writeTestFile(t *testing.T, path string, contents []byte, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, contents, mode); err != nil {
		t.Fatal(err)
	}
}

func appendTestFile(t *testing.T, path string, contents []byte) {
	t.Helper()
	file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.Write(contents); err != nil {
		_ = file.Close()
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
}

func assertCachedPaths(t *testing.T, root string, want []string) {
	t.Helper()
	command := exec.Command("git", "diff", "--cached", "--name-only")
	command.Dir = root
	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("read cached paths: %v\n%s", err, output)
	}
	got := strings.Fields(string(output))
	sort.Strings(got)
	want = append([]string(nil), want...)
	sort.Strings(want)
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("cached path mismatch\nwant: %q\ngot:  %q", want, got)
	}
}

func expectStageFailure(t *testing.T, root string, arguments ...string) {
	t.Helper()
	command := exec.Command(filepath.Join(root, "scripts", "stage-exact.sh"), arguments...)
	command.Dir = root
	if output, err := command.CombinedOutput(); err == nil {
		t.Fatalf("stage-exact accepted invalid repository state: %s", output)
	}
}

func runGit(t *testing.T, root string, arguments ...string) {
	t.Helper()
	command := exec.Command("git", arguments...)
	command.Dir = root
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("git %q: %v\n%s", arguments, err, output)
	}
}

func taskFileAllowlists(t *testing.T, plan string) map[string][]string {
	t.Helper()
	allowlists := make(map[string][]string)
	var task string
	inFiles := false
	seenFile := false
	for _, line := range strings.Split(plan, "\n") {
		if strings.HasPrefix(line, "## Task ") {
			rest := strings.TrimPrefix(line, "## Task ")
			task = strings.TrimSpace(strings.SplitN(rest, ":", 2)[0])
			inFiles = false
			seenFile = false
			continue
		}
		if task == "" {
			continue
		}
		if strings.TrimSpace(line) == "**Files:**" || strings.TrimSpace(line) == "**Files produced only after a successful reviewed run:**" {
			inFiles = true
			seenFile = false
			allowlists[task] = nil
			continue
		}
		if inFiles && seenFile && strings.TrimSpace(line) == "" {
			inFiles = false
			continue
		}
		if !inFiles || !strings.HasPrefix(line, "- ") || !(strings.HasPrefix(line, "- Create") || strings.HasPrefix(line, "- Modify") || strings.HasPrefix(line, "- Append only sanitized evidence to:")) {
			continue
		}
		seenFile = true
		start := strings.IndexByte(line, '`')
		end := strings.LastIndexByte(line, '`')
		if start < 0 || end <= start {
			continue
		}
		allowlists[task] = append(allowlists[task], line[start+1:end])
	}
	if len(allowlists) == 0 {
		t.Fatal("plan has no Files allowlists")
	}
	return allowlists
}

func runStageExact(t *testing.T, root string, arguments ...string) string {
	t.Helper()
	command := exec.Command(filepath.Join(root, "scripts", "stage-exact.sh"), arguments...)
	command.Dir = root
	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("stage-exact %q: %v\n%s", arguments, err, output)
	}
	return string(output)
}

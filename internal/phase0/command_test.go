package phase0

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestFixtureWritesAreRestrictiveAndRejectUnsafeTargets(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(base, "new", "pro")
	files := map[string][]byte{"responses-turn1.http.json": []byte(`{"safe":true}`), "responses-turn2.http.json": []byte(`{"safe":true}`)}
	if err := writeFiles(out, files); err != nil {
		t.Fatal(err)
	}
	dir, _ := os.Stat(out)
	if dir.Mode().Perm() != 0700 {
		t.Fatal("unsafe directory mode")
	}
	for name, want := range files {
		path := filepath.Join(out, name)
		got, err := os.ReadFile(path)
		if err != nil || !bytes.Equal(got, want) {
			t.Fatal("incorrect persisted bytes")
		}
		info, _ := os.Stat(path)
		if info.Mode().Perm() != 0600 {
			t.Fatal("unsafe file mode")
		}
	}
	if err := writeFiles(out, files); err == nil {
		t.Fatal("overwrote existing capture")
	}
	linked := filepath.Join(base, "linked")
	if err := os.Symlink(filepath.Join(base, "new"), linked); err != nil {
		t.Fatal(err)
	}
	if err := writeFiles(filepath.Join(linked, "escape"), files); err == nil {
		t.Fatal("followed directory symlink")
	}
	if err := writeFiles(filepath.Join(base, "bad"), map[string][]byte{"../escape.json": []byte(`{}`)}); err == nil {
		t.Fatal("accepted traversal filename")
	}
	if _, err := os.Stat(filepath.Join(base, "bad")); !os.IsNotExist(err) {
		t.Fatal("partially published failed capture")
	}
}

func TestCLIRejectsSecretsAndErrorsWithoutEchoingInputs(t *testing.T) {
	for _, args := range [][]string{
		{"--header", "Authorization=Bearer synthetic-secret"},
		{"--header", "Cookie=synthetic-secret"},
		{"--timeout", "synthetic-secret"},
		{"--auth-file", "/synthetic-private-path", "--subscription", "pro"},
		{"--unknown-synthetic-secret"},
	} {
		var out, diagnostic bytes.Buffer
		if RunCLI(context.Background(), args, &out, &diagnostic) == 0 {
			t.Fatal("accepted invalid arguments")
		}
		if strings.Contains(out.String()+diagnostic.String(), "synthetic-") {
			t.Fatal("CLI echoed sensitive input")
		}
	}
	var out, diagnostic bytes.Buffer
	if RunCLI(context.Background(), []string{"--help"}, &out, &diagnostic) != 0 || !strings.Contains(out.String(), "--subscription") {
		t.Fatal("help unavailable")
	}
}

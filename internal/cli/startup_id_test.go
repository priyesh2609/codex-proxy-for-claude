package cli

import (
	"os"
	"path/filepath"
	"testing"
)

func TestStartupIDExclusivePhysicalPrivate(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err = os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "startup-id")
	id, err := writeStartupID(dir, path)
	if err != nil || len(id) != 32 {
		t.Fatalf("private startup identity unavailable: %v", err)
	}
	b, err := os.ReadFile(path)
	if err != nil || string(b) != id+"\n" {
		t.Fatal("startup file disagrees")
	}
	st, err := os.Stat(path)
	if err != nil || st.Mode().Perm() != 0600 {
		t.Fatal("startup file not private")
	}
	if _, err = writeStartupID(dir, path); err == nil {
		t.Fatal("stale startup file accepted")
	}
	if _, err = writeStartupID(dir, filepath.Join(filepath.Dir(dir), "outside")); err == nil {
		t.Fatal("outside startup path accepted")
	}
}

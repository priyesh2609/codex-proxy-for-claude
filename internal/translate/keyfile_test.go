package translate_test

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"codex-proxy-for-claude/internal/translate"
)

func gatewayDataDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestGatewaySignatureKeyCreatesAndReusesExactly32Bytes(t *testing.T) {
	dir := gatewayDataDir(t)
	first, err := translate.LoadGatewaySignatureKey(dir, "")
	if err != nil || len(first.Key) != 32 || first.Warning != "" {
		t.Fatalf("create: err=%v key_bytes=%d", err, len(first.Key))
	}
	path := filepath.Join(dir, translate.SignatureKeyFileName)
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 || info.Size() != 32 {
		t.Fatalf("persisted key file: %v %v", info.Mode(), err)
	}
	onDisk, _ := os.ReadFile(path)
	again, err := translate.LoadGatewaySignatureKey(dir, "")
	if err != nil || !bytes.Equal(again.Key, first.Key) || !bytes.Equal(onDisk, first.Key) {
		t.Fatalf("reuse: %v", err)
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 {
		t.Fatalf("data dir holds %d entries, want exactly the key", len(entries))
	}
}

func TestGatewaySignatureKeyEnvironmentKey(t *testing.T) {
	dir := gatewayDataDir(t)
	env := bytes.Repeat([]byte{3}, 32)
	got, err := translate.LoadGatewaySignatureKey(dir, base64.StdEncoding.EncodeToString(env))
	if err != nil || !bytes.Equal(got.Key, env) {
		t.Fatalf("environment key: %v", err)
	}
	if got, err := translate.LoadGatewaySignatureKey(dir, base64.StdEncoding.EncodeToString(env)); err != nil || !bytes.Equal(got.Key, env) {
		t.Fatalf("matching environment reload: %v", err)
	}
	other := bytes.Repeat([]byte{4}, 32)
	got, err = translate.LoadGatewaySignatureKey(dir, base64.StdEncoding.EncodeToString(other))
	if !errors.Is(err, translate.ErrSignatureKeyConflict) || len(got.Key) != 0 {
		t.Fatalf("conflicting environment key: %v key_bytes=%d", err, len(got.Key))
	}
	if onDisk, _ := os.ReadFile(filepath.Join(dir, translate.SignatureKeyFileName)); !bytes.Equal(onDisk, env) {
		t.Fatal("conflict changed the persistent key")
	}
}

func TestGatewaySignatureKeyFailsClosed(t *testing.T) {
	write := func(content []byte, mode os.FileMode) func(string) error {
		return func(dir string) error {
			path := filepath.Join(dir, translate.SignatureKeyFileName)
			if err := os.WriteFile(path, content, 0o600); err != nil {
				return err
			}
			return os.Chmod(path, mode)
		}
	}
	for _, c := range []struct {
		name  string
		setup func(string) error
		env   string
		want  error
	}{
		{"group-readable dir", func(dir string) error { return os.Chmod(dir, 0o750) }, "", translate.ErrSignatureKeyUnavailable},
		{"world-readable key", write(bytes.Repeat([]byte{1}, 32), 0o644), "", translate.ErrSignatureKeyMalformed},
		{"short key", write(bytes.Repeat([]byte{1}, 31), 0o600), "", translate.ErrSignatureKeyMalformed},
		{"empty key", write(nil, 0o600), "", translate.ErrSignatureKeyMalformed},
		{"symlinked key", func(dir string) error {
			target := filepath.Join(dir, "target")
			if err := os.WriteFile(target, bytes.Repeat([]byte{1}, 32), 0o600); err != nil {
				return err
			}
			return os.Symlink(target, filepath.Join(dir, translate.SignatureKeyFileName))
		}, "", translate.ErrSignatureKeyMalformed},
		{"directory key", func(dir string) error { return os.Mkdir(filepath.Join(dir, translate.SignatureKeyFileName), 0o700) }, "", translate.ErrSignatureKeyMalformed},
		{"environment not base64", nil, "%%%", translate.ErrSignatureKeyMalformed},
		{"environment 31 bytes", nil, base64.StdEncoding.EncodeToString(make([]byte, 31)), translate.ErrSignatureKeyMalformed},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := gatewayDataDir(t)
			if c.setup != nil {
				if err := c.setup(dir); err != nil {
					t.Fatal(err)
				}
			}
			before, _ := os.ReadFile(filepath.Join(dir, translate.SignatureKeyFileName))
			got, err := translate.LoadGatewaySignatureKey(dir, c.env)
			if !errors.Is(err, c.want) || len(got.Key) != 0 || got.Warning != "" {
				t.Fatalf("err=%v want %v key_bytes=%d warning=%q", err, c.want, len(got.Key), got.Warning)
			}
			after, _ := os.ReadFile(filepath.Join(dir, translate.SignatureKeyFileName))
			if !bytes.Equal(before, after) {
				t.Fatal("failed load changed the key file")
			}
		})
	}
	symDir := t.TempDir()
	link := filepath.Join(symDir, "link")
	if err := os.Symlink(gatewayDataDir(t), link); err != nil {
		t.Fatal(err)
	}
	if _, err := translate.LoadGatewaySignatureKey(link, ""); !errors.Is(err, translate.ErrSignatureKeyUnavailable) {
		t.Fatalf("symlinked data dir: %v", err)
	}
	if _, err := translate.LoadGatewaySignatureKey(filepath.Join(symDir, "missing"), ""); !errors.Is(err, translate.ErrSignatureKeyUnavailable) {
		t.Fatalf("missing data dir: %v", err)
	}
}

func TestGatewaySignatureKeyConcurrentCreatorsConverge(t *testing.T) {
	dir := gatewayDataDir(t)
	const workers = 16
	keys := make([][]byte, workers)
	errs := make([]error, workers)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			r, err := translate.LoadGatewaySignatureKey(dir, "")
			keys[i], errs[i] = r.Key, err
		}()
	}
	close(start)
	wg.Wait()
	for i := range workers {
		if errs[i] != nil || len(keys[i]) != 32 || !bytes.Equal(keys[i], keys[0]) {
			t.Fatalf("worker %d: err=%v", i, errs[i])
		}
	}
}

func TestGatewaySignatureKeyErrorsAndResultRedacted(t *testing.T) {
	dir := gatewayDataDir(t)
	env := bytes.Repeat([]byte{'Q'}, 32)
	got, err := translate.LoadGatewaySignatureKey(dir, base64.StdEncoding.EncodeToString(env))
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"%v", "%+v", "%#v", "%s"} {
		if strings.Contains(fmt.Sprintf(f, got), string(env)) {
			t.Fatalf("%s exposes key bytes", f)
		}
	}
	_, err = translate.LoadGatewaySignatureKey(dir, base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{'R'}, 32)))
	if err == nil || strings.Contains(err.Error(), "QQQQ") || strings.Contains(err.Error(), "RRRR") {
		t.Fatalf("conflict error leaks key material: %v", err)
	}
}

// The pinned-only surface keeps its explicit warn-and-continue loader; only
// the multi-provider gateway uses the strict loader above.
func TestPinnedOnlySignatureKeyCompatibility(t *testing.T) {
	dir := gatewayDataDir(t)
	legacy := bytes.Repeat([]byte{9}, 64)
	if err := os.WriteFile(filepath.Join(dir, translate.SignatureKeyFileName), legacy, 0o600); err != nil {
		t.Fatal(err)
	}
	if r := translate.LoadSignatureKey(dir, ""); r.Warning != "" || !bytes.Equal(r.Key, legacy) {
		t.Fatalf("pinned-only loader rejected a legacy key: %q", r.Warning)
	}
	// A v1 64-byte key also keeps working for the gateway (spec section 10.3
	// uses every byte of the existing key; README documents >= 32 bytes).
	if got, err := translate.LoadGatewaySignatureKey(dir, ""); err != nil || !bytes.Equal(got.Key, legacy) {
		t.Fatalf("gateway loader rejected a v1 64-byte key: %v", err)
	}
	if got, err := translate.LoadGatewaySignatureKey(dir, base64.StdEncoding.EncodeToString(legacy)); err != nil || !bytes.Equal(got.Key, legacy) {
		t.Fatalf("gateway loader rejected a matching 64-byte environment key: %v", err)
	}
	bad := t.TempDir()
	_ = os.Chmod(bad, 0o755)
	if r := translate.LoadSignatureKey(bad, ""); len(r.Key) != 0 || r.Warning == "" {
		t.Fatal("pinned-only loader no longer warns and continues")
	}
}

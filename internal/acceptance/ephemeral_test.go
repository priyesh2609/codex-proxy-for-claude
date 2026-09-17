package acceptance

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"codex-proxy-for-claude/internal/clientkeys"
	"codex-proxy-for-claude/internal/store"
)

func TestWithEphemeralClientKeyRevokesAfterSuccessAndFailure(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name        string
		callbackErr error
		wantCode    ErrorCode
	}{
		{name: "success"},
		{name: "callback failure", callbackErr: errors.New("synthetic callback failure"), wantCode: ErrorEphemeralKey},
		{name: "safe controller failure", callbackErr: &AcceptanceError{code: ErrorEvidence, scenario: "synthetic", step: 1}, wantCode: ErrorEvidence},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			dataDir := t.TempDir()
			var observedKey string
			err := withEphemeralClientKey(context.Background(), dataDir, func(key string) error {
				observedKey = key
				if !strings.HasPrefix(key, "cdx_") {
					t.Error("callback did not receive a cdx key")
				}
				return test.callbackErr
			})
			if test.wantCode != "" {
				assertErrorCode(t, err, test.wantCode)
			} else if err != nil {
				t.Fatalf("withEphemeralClientKey: %v", err)
			}
			if err != nil && strings.Contains(err.Error(), observedKey) {
				t.Fatal("ephemeral helper error exposed plaintext key")
			}

			database, err := store.Open(dataDir)
			if err != nil {
				t.Fatalf("reopen store: %v", err)
			}
			defer database.Close()
			records, err := clientkeys.New(database).List(context.Background())
			if err != nil {
				t.Fatalf("list keys: %v", err)
			}
			if len(records) != 1 || records[0].User != "acceptance" || records[0].Device != "local" || records[0].Application != "controller" || records[0].RevokedAt == "" {
				t.Fatalf("ephemeral key was not revoked with static identity: %#v", records)
			}
			found, err := clientkeys.New(database).Lookup(context.Background(), observedKey)
			if err != nil || found != nil {
				t.Fatalf("revoked plaintext remained usable: record=%#v err=%v", found, err)
			}
			if err := filepath.Walk(dataDir, func(path string, info os.FileInfo, walkErr error) error {
				if walkErr != nil || info.IsDir() {
					return walkErr
				}
				contents, readErr := os.ReadFile(path)
				if readErr != nil {
					return readErr
				}
				if bytes.Contains(contents, []byte(observedKey)) {
					t.Error("ephemeral plaintext was persisted")
				}
				return nil
			}); err != nil {
				t.Fatalf("scan ephemeral store: %v", err)
			}
		})
	}
}

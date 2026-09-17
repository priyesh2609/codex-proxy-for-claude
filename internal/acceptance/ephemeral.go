package acceptance

import (
	"context"
	"errors"
	"strings"
	"time"

	"codex-proxy-for-claude/internal/clientkeys"
	"codex-proxy-for-claude/internal/store"
)

// withEphemeralClientKey opens its own WAL-capable store handle, issues one
// unpinned client key, and revokes it regardless of the scenario result. The
// plaintext exists only for the duration of run and is never included in an
// error.
func withEphemeralClientKey(ctx context.Context, dataDir string, run func(string) error) (resultErr error) {
	if ctx == nil || strings.TrimSpace(dataDir) == "" || run == nil {
		return &AcceptanceError{code: ErrorEphemeralKey, scenario: "key-lifecycle"}
	}
	database, err := store.Open(dataDir)
	if err != nil {
		return &AcceptanceError{code: ErrorEphemeralKey, scenario: "key-lifecycle"}
	}
	defer database.Close()
	keys := clientkeys.New(database)
	issued, err := keys.Issue(ctx, clientkeys.Attributes{
		User: "acceptance", Device: "local", Application: "controller", Label: "live-acceptance",
	})
	if err != nil {
		return &AcceptanceError{code: ErrorEphemeralKey, scenario: "key-lifecycle"}
	}
	plaintext := issued.Plaintext
	issued.Plaintext = ""
	defer func() {
		plaintext = ""
		revokeContext, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := keys.Revoke(revokeContext, issued.ID); err != nil {
			resultErr = &AcceptanceError{code: ErrorEphemeralKey, scenario: "key-revoke"}
		}
	}()
	if err := run(plaintext); err != nil {
		var acceptanceError *AcceptanceError
		if errors.As(err, &acceptanceError) {
			return acceptanceError
		}
		return &AcceptanceError{code: ErrorEphemeralKey, scenario: "scenario"}
	}
	return nil
}

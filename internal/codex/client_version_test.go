package codex

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"codex-proxy-for-claude/internal/credentials"
	"codex-proxy-for-claude/internal/oauth"
)

// TestDeclaredClientVersionMovesCatalogueQueryAndBothHeadersTogether: the
// backend lists models by the declared version, so the catalogue query, the
// User-Agent, and the version header must always say the same thing.
func TestDeclaredClientVersionMovesCatalogueQueryAndBothHeadersTogether(t *testing.T) {
	for _, test := range []struct {
		name    string
		option  string
		version string
	}{
		{"default is unchanged", "", Version},
		{"explicit release", "0.164.0", "0.164.0"},
	} {
		t.Run(test.name, func(t *testing.T) {
			database, manager, _ := testManager(t, credentials.Pro)
			catalog, err := NewCatalog(context.Background(), database)
			if err != nil {
				t.Fatal(err)
			}
			var requestURL string
			var headers http.Header
			upstream := &http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
				requestURL, headers = request.URL.String(), request.Header.Clone()
				return response(http.StatusOK, nil, io.NopCloser(strings.NewReader(`{"models":[{"slug":"m","context_window":10,"max_context_window":20}]}`))), nil
			})}
			refresher := oauth.New(manager, &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				return nil, errors.New("refresh not expected")
			})}, "https://oauth.test/token")
			client, err := NewClient(credentials.Pro, refresher, ClientOptions{HTTPClient: upstream, Catalog: catalog, ClientVersion: test.option})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := client.RefreshCatalog(context.Background()); err != nil {
				t.Fatal(err)
			}
			if want := "https://chatgpt.com/backend-api/codex/models?client_version=" + test.version; requestURL != want {
				t.Fatalf("catalogue url = %s, want %s", requestURL, want)
			}
			if got := headers.Get("User-Agent"); got != Originator+"/"+test.version {
				t.Fatalf("User-Agent = %q, want %q", got, Originator+"/"+test.version)
			}
			if got := headers.Get("version"); got != test.version {
				t.Fatalf("version header = %q, want %q", got, test.version)
			}
			if headers.Get("originator") != Originator {
				t.Fatalf("originator = %q", headers.Get("originator"))
			}
		})
	}
}

func TestInvalidDeclaredClientVersionIsRejectedBeforeAnyRequest(t *testing.T) {
	_, manager, _ := testManager(t, credentials.Pro)
	refresher := oauth.New(manager, &http.Client{}, "https://oauth.test/token")
	for _, bad := range []string{"0.164", "v0.164.0", "0.164.0-beta", "0.164.0\r\nX-Evil: 1", "0.164.0&x=1", "1234.0.0", " 0.164.0", "a.b.c"} {
		if _, err := NewClient(credentials.Pro, refresher, ClientOptions{ClientVersion: bad}); err == nil {
			t.Fatalf("version %q was accepted", bad)
		}
	}
}

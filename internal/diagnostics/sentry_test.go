package diagnostics_test

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"codex-proxy-for-claude/internal/diagnostics"
	"github.com/getsentry/sentry-go"
)

type captureSentryTransport struct {
	mu     sync.Mutex
	events []*sentry.Event
}

func (*captureSentryTransport) Configure(sentry.ClientOptions)        {}
func (*captureSentryTransport) Flush(time.Duration) bool              { return true }
func (*captureSentryTransport) FlushWithContext(context.Context) bool { return true }
func (*captureSentryTransport) Close()                                {}
func (transport *captureSentryTransport) SendEvent(event *sentry.Event) {
	transport.mu.Lock()
	defer transport.mu.Unlock()
	transport.events = append(transport.events, event)
}

func TestReporterSendsOnlySanitizedErrorsToOptionalSentry(t *testing.T) {
	transport := &captureSentryTransport{}
	reporter, err := diagnostics.NewReporter(diagnostics.ReporterOptions{
		DataDir: t.TempDir(), Enabled: true, Retention: 7 * 24 * time.Hour, MaxBytes: 1 << 20,
		SentryDSN: "https://public@example.invalid/1", SentryEnvironment: "test", SentryRelease: "codex-proxy@2026.09.17+1",
		SentryTransport: transport,
	})
	if err != nil {
		t.Fatal(err)
	}
	reporter.Capture(diagnostics.Event{
		RequestID: "request-1", Status: 400, Subscription: "pro", ErrorType: "invalid_request_error",
		Provider: diagnostics.ProviderError{Type: "invalid_request_error", Code: "missing_required_parameter", Param: "input[2].output", Message: "Bearer cdx_SECRET"},
		Shape:    diagnostics.RequestShape{Model: "gpt-5.6-sol", BodySHA256: strings.Repeat("a", 64), InputItems: 3},
	})
	if err := reporter.Close(context.Background()); err != nil {
		t.Fatal(err)
	}

	transport.mu.Lock()
	defer transport.mu.Unlock()
	if len(transport.events) != 1 {
		t.Fatalf("Sentry events=%d, want 1", len(transport.events))
	}
	event := transport.events[0]
	if event.Level != sentry.LevelError || event.Environment != "test" || event.Release != "codex-proxy@2026.09.17+1" || event.Request != nil || event.User.ID != "" || len(event.Breadcrumbs) != 0 || len(event.Attachments) != 0 {
		t.Fatalf("unsafe Sentry envelope fields: %#v", event)
	}
	encoded, err := json.Marshal(event)
	if err != nil {
		t.Fatal(err)
	}
	text := string(encoded)
	for _, wanted := range []string{"request-1", "missing_required_parameter", "input[2].output"} {
		if !strings.Contains(text, wanted) {
			t.Fatalf("Sentry event missing %q: %s", wanted, text)
		}
	}
	for _, forbidden := range []string{"Bearer", "cdx_SECRET", "authorization", "access_token", "refresh_token", "encrypted_content"} {
		if strings.Contains(text, forbidden) {
			t.Fatalf("Sentry event leaked %q: %s", forbidden, text)
		}
	}
}

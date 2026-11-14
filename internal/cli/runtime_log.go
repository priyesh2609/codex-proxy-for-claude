package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"sync"
	"unicode"

	"codex-proxy-for-claude/internal/diagnostics"
	"codex-proxy-for-claude/internal/httpserver"
)

type diagnosticCapturer interface {
	Capture(diagnostics.Event)
}

type runtimeLogger struct {
	mu      sync.Mutex
	writer  io.Writer
	capture diagnosticCapturer
}

func newRuntimeLogger(writer io.Writer, capturers ...diagnosticCapturer) *runtimeLogger {
	logger := &runtimeLogger{writer: writer}
	if len(capturers) != 0 {
		logger.capture = capturers[0]
	}
	return logger
}

func (logger *runtimeLogger) warning(message string) {
	if logger == nil || logger.writer == nil {
		return
	}
	logger.mu.Lock()
	defer logger.mu.Unlock()
	fmt.Fprintf(logger.writer, "%s: warning: %s\n", binaryName, message)
}

// request is the single consumer of RequestCompletion: the end of the
// requestAudit -> RequestCompletion -> runtimeLogger -> diagnostics.Event
// path. Every closed section-13 field and the stream failure are copied
// into the diagnostic event, which the reporter sanitizes again before JSONL
// or Sentry; routine stderr carries only bounded identifiers and closed
// enum values.
func (logger *runtimeLogger) request(event httpserver.RequestCompletion) {
	if logger == nil {
		return
	}
	if event.Status >= 400 && event.Status <= 599 && logger.capture != nil {
		logger.capture.Capture(diagnostics.Event{
			RequestID: event.RequestID, Subscription: event.Subscription, Alias: event.Alias,
			ActualModel: event.ActualModel, Status: event.Status, ErrorType: event.ErrorType,
			Diagnostics: append([]string(nil), event.Diagnostics...), Provider: event.Provider,
			Stream: event.Stream, Shape: event.Shape,
			ProviderKind: event.ProviderKind, AccountRoute: event.AccountRoute,
			TransitionDirection: event.TransitionDirection, HandoffOutcome: event.HandoffOutcome,
			HandoffFailure: event.HandoffFailure, UpstreamRequestID: event.UpstreamRequestID,
			CommitState: event.CommitState, TransportOutcome: event.TransportOutcome,
			ObserverOutcome: event.ObserverOutcome,
		})
	}
	if logger.writer == nil {
		return
	}
	payload := struct {
		Level               string   `json:"level"`
		Event               string   `json:"event"`
		RequestID           string   `json:"request_id"`
		Subscription        string   `json:"subscription,omitempty"`
		Alias               string   `json:"alias,omitempty"`
		ActualModel         string   `json:"actual_model,omitempty"`
		Status              int      `json:"status"`
		Diagnostics         []string `json:"diagnostics,omitempty"`
		ProviderKind        string   `json:"provider_kind,omitempty"`
		AccountRoute        string   `json:"account_route,omitempty"`
		TransitionDirection string   `json:"transition_direction,omitempty"`
		HandoffOutcome      string   `json:"handoff_outcome,omitempty"`
		HandoffFailure      string   `json:"handoff_failure,omitempty"`
		CommitState         string   `json:"commit_state,omitempty"`
		TransportOutcome    string   `json:"transport_outcome,omitempty"`
		ObserverOutcome     string   `json:"observer_outcome,omitempty"`
	}{
		Level: "info", Event: "request_complete", RequestID: event.RequestID,
		Subscription: safeLogIdentifier(event.Subscription), Alias: safeLogIdentifier(event.Alias), ActualModel: safeLogIdentifier(event.ActualModel),
		Status: event.Status, Diagnostics: append([]string(nil), event.Diagnostics...),
		ProviderKind:        closedValue(string(event.ProviderKind), event.ProviderKind.Valid()),
		AccountRoute:        closedValue(string(event.AccountRoute), event.AccountRoute.Valid()),
		TransitionDirection: closedValue(string(event.TransitionDirection), event.TransitionDirection.Valid()),
		HandoffOutcome:      closedValue(string(event.HandoffOutcome), event.HandoffOutcome.Valid()),
		HandoffFailure:      closedValue(string(event.HandoffFailure), event.HandoffFailure.Valid()),
		CommitState:         closedValue(string(event.CommitState), event.CommitState.Valid()),
		TransportOutcome:    closedValue(string(event.TransportOutcome), event.TransportOutcome.Valid()),
		ObserverOutcome:     closedValue(string(event.ObserverOutcome), event.ObserverOutcome.Valid()),
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return
	}
	logger.mu.Lock()
	defer logger.mu.Unlock()
	_, _ = fmt.Fprintln(logger.writer, string(encoded))
}

// code writes one fixed, value-free runtime diagnostic code (a gateway
// contract code, a rejected registry refresh, or the bounded HTTP server
// error). Anything outside the code grammar is replaced, never echoed.
func (logger *runtimeLogger) code(code string) {
	if !diagnosticCode(code) {
		code = "invalid_diagnostic_code"
	}
	logger.warning(code)
}

// registryRejected reports one rejected model-registry refresh by its
// value-free rejection code; the last valid snapshot keeps serving.
func (logger *runtimeLogger) registryRejected(code string) {
	if !diagnosticCode(code) {
		code = "rejected"
	}
	logger.code("model_registry_" + code)
}

// serverError is the httpserver.ServerErrorSink: it carries only the fixed
// code and the bounded suppressed count.
func (logger *runtimeLogger) serverError(code string, suppressed int) {
	if !diagnosticCode(code) {
		code = "invalid_diagnostic_code"
	}
	if suppressed > 0 {
		logger.warning(fmt.Sprintf("%s suppressed=%d", code, suppressed))
		return
	}
	logger.warning(code)
}

func diagnosticCode(code string) bool {
	if code == "" || len(code) > 64 {
		return false
	}
	for i := 0; i < len(code); i++ {
		c := code[i]
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '_') {
			return false
		}
	}
	return true
}

func closedValue(value string, valid bool) string {
	if !valid {
		return ""
	}
	return value
}

func safeLogIdentifier(value string) string {
	if value == "" || len(value) > 128 || strings.TrimSpace(value) != value {
		return ""
	}
	for _, r := range value {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || strings.ContainsRune("-_.:[]/", r) {
			continue
		}
		return ""
	}
	return value
}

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

func (logger *runtimeLogger) request(event httpserver.RequestCompletion) {
	if logger == nil {
		return
	}
	if event.Status >= 400 && event.Status <= 599 && logger.capture != nil {
		logger.capture.Capture(diagnostics.Event{
			RequestID: event.RequestID, Subscription: event.Subscription, Alias: event.Alias,
			ActualModel: event.ActualModel, Status: event.Status, ErrorType: event.ErrorType,
			Diagnostics: append([]string(nil), event.Diagnostics...), Provider: event.Provider, Shape: event.Shape,
		})
	}
	if logger.writer == nil {
		return
	}
	payload := struct {
		Level        string   `json:"level"`
		Event        string   `json:"event"`
		RequestID    string   `json:"request_id"`
		Subscription string   `json:"subscription,omitempty"`
		Alias        string   `json:"alias,omitempty"`
		ActualModel  string   `json:"actual_model,omitempty"`
		Status       int      `json:"status"`
		Diagnostics  []string `json:"diagnostics,omitempty"`
	}{
		Level: "info", Event: "request_complete", RequestID: event.RequestID,
		Subscription: safeLogIdentifier(event.Subscription), Alias: safeLogIdentifier(event.Alias), ActualModel: safeLogIdentifier(event.ActualModel),
		Status: event.Status, Diagnostics: append([]string(nil), event.Diagnostics...),
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return
	}
	logger.mu.Lock()
	defer logger.mu.Unlock()
	_, _ = fmt.Fprintln(logger.writer, string(encoded))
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

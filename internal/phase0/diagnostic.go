package phase0

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"mime"
	"net/http"
	"strings"
)

// Error diagnostics are classifications, never interpolated upstream material.
// Even an unknown media-type token or JSON field name can contain an identifier.
func diagnosticMediaType(value string) string {
	if strings.TrimSpace(value) == "" {
		return "missing"
	}
	media, _, err := mime.ParseMediaType(value)
	if err != nil {
		return "invalid"
	}
	switch media {
	case "text/event-stream", "application/json", "application/problem+json", "text/html", "text/plain", "application/octet-stream":
		return media
	default:
		return "unrecognized"
	}
}

func diagnosticJSONKind(value []byte) string {
	value = bytes.TrimSpace(value)
	if len(value) == 0 {
		return "non_json"
	}
	switch value[0] {
	case '{':
		return "object"
	case '[':
		return "array"
	case '"':
		return "string"
	case 'n':
		return "null"
	case 't', 'f':
		return "boolean"
	default:
		return "number"
	}
}

func unexpectedResponse(ctx context.Context, response *http.Response, limit int, expectSSE bool) error {
	reason := "upstream HTTP error"
	if expectSSE && response.StatusCode >= 200 && response.StatusCode < 300 {
		reason = "expected Responses SSE"
	}
	prefix := fmt.Sprintf("HTTP status %d: %s; media_type=%s", response.StatusCode, reason, diagnosticMediaType(response.Header.Get("Content-Type")))
	body, err := readBounded(ctx, response.Body, min(limit, 64<<10))
	if err != nil {
		return fmt.Errorf("%s; diagnostic=%w", prefix, err)
	}
	kind := "non_json"
	fields := []string{}
	if _, _, err := walkJSON(body); err == nil {
		kind = diagnosticJSONKind(body)
		if kind == "object" {
			var object map[string]json.RawMessage
			_ = json.Unmarshal(body, &object)
			// Fixed names and type labels only. No arbitrary keys or values escape,
			// including error messages/codes, response IDs, model names, or headers.
			for _, name := range []string{"code", "detail", "error", "id", "message", "model", "object", "output", "response", "status", "type", "usage"} {
				if value, ok := object[name]; ok {
					fields = append(fields, name+":"+diagnosticJSONKind(value))
				}
			}
		}
	}
	fieldList := "none"
	if len(fields) > 0 {
		fieldList = strings.Join(fields, ",")
	}
	return fmt.Errorf("%s; json_kind=%s; fields=%s", prefix, kind, fieldList)
}

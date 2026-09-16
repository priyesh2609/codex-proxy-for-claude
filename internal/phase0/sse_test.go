package phase0

import (
	"context"
	"errors"
	"strings"
	"testing"
)

const completedSSE = "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\",\"output\":[{\"type\":\"reasoning\",\"encrypted_content\":\"synthetic-continuity\"}],\"usage\":{\"input_tokens\":12,\"output_tokens\":3,\"input_tokens_details\":{\"cached_tokens\":4}}}}\n\n"

func TestSSECapturesRawFramesAndRejectsUnsafeStreams(t *testing.T) {
	raw := ": keepalive\r\nevent: response.created\r\ndata: {\"type\":\"response.created\"}\r\n\r\n" + completedSSE
	frames, err := CaptureSSE(context.Background(), strings.NewReader(raw), DefaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	if len(frames) != 2 || frames[0].Event != "response.created" || frames[0].Raw != strings.Split(raw, "event: response.completed")[0] {
		t.Fatal("frame bytes not retained")
	}
	for name, input := range map[string]string{
		"bad_json":               "data: not-json\n\n",
		"truncated_frame":        strings.TrimSuffix(completedSSE, "\n"),
		"missing_completion":     "data: {\"type\":\"response.created\"}\n\n",
		"done_before_completion": "data: [DONE]\n\n",
		"field_without_colon":    "data broken\n\n",
		"event_after_terminal":   completedSSE + "data: {\"type\":\"response.created\"}\n\n",
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := CaptureSSE(context.Background(), strings.NewReader(input), DefaultLimits()); err == nil {
				t.Fatal("accepted malformed/truncated SSE")
			}
		})
	}
}

func TestSSEEnforcesAllBoundsAndCancellation(t *testing.T) {
	for _, kind := range []string{"body", "line", "frame", "events", "lines"} {
		t.Run(kind, func(t *testing.T) {
			limits := DefaultLimits()
			input := completedSSE
			switch kind {
			case "body":
				limits.BodyBytes = 32
			case "line":
				limits.LineBytes = 32
			case "frame":
				limits.FrameBytes = 32
			case "events":
				limits.Events = 1
				input = "data: {\"type\":\"response.created\"}\n\n" + input
			case "lines":
				limits.Lines = 1
			}
			if _, err := CaptureSSE(context.Background(), strings.NewReader(input), limits); err == nil {
				t.Fatal("bound not enforced")
			}
		})
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := CaptureSSE(ctx, strings.NewReader(completedSSE), DefaultLimits()); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation not honored: %v", err)
	}
}

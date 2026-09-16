package phase0

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
)

type Limits struct{ BodyBytes, LineBytes, FrameBytes, Events, Lines int }

func DefaultLimits() Limits { return Limits{16 << 20, 1 << 20, 2 << 20, 20000, 100000} }

type Frame struct {
	Event string `json:"event"`
	Data  string `json:"data"`
	Raw   string `json:"raw"`
}

func CaptureSSE(ctx context.Context, reader io.Reader, limits Limits) ([]Frame, error) {
	if limits.BodyBytes < 1 || limits.LineBytes < 1 || limits.FrameBytes < 1 || limits.Events < 1 || limits.Lines < 1 {
		return nil, errors.New("invalid capture limits")
	}
	br := bufio.NewReaderSize(io.LimitReader(reader, int64(limits.BodyBytes)+1), min(limits.LineBytes+1, 64<<10))
	var frames []Frame
	var raw bytes.Buffer
	var data []string
	event := ""
	total, lines := 0, 0
	terminal := false
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var line []byte
		for {
			part, err := br.ReadSlice('\n')
			line = append(line, part...)
			total += len(part)
			if total > limits.BodyBytes {
				return nil, errors.New("SSE body exceeds byte limit")
			}
			if len(line) > limits.LineBytes {
				return nil, errors.New("SSE line exceeds byte limit")
			}
			if err == bufio.ErrBufferFull {
				continue
			}
			if err != nil {
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				if err != io.EOF {
					return nil, errors.New("SSE read failed")
				}
				if len(line) != 0 || raw.Len() != 0 {
					return nil, errors.New("truncated SSE frame")
				}
				if !terminal {
					return nil, errors.New("SSE ended without terminal response")
				}
				return frames, nil
			}
			break
		}
		lines++
		if lines > limits.Lines {
			return nil, errors.New("SSE exceeds line count limit")
		}
		raw.Write(line)
		if raw.Len() > limits.FrameBytes {
			return nil, errors.New("SSE frame exceeds byte limit")
		}
		content := strings.TrimSuffix(strings.TrimSuffix(string(line), "\n"), "\r")
		if content == "" {
			if len(data) > 0 {
				payload := strings.Join(data, "\n")
				if payload == "[DONE]" {
					if !terminal {
						return nil, errors.New("SSE done before terminal response")
					}
				} else {
					if terminal {
						return nil, errors.New("SSE event after terminal response")
					}
					var shape struct {
						Type string `json:"type"`
					}
					if json.Unmarshal([]byte(payload), &shape) != nil || shape.Type == "" {
						return nil, errors.New("malformed SSE data")
					}
					if event != "" && event != shape.Type {
						return nil, errors.New("SSE event type mismatch")
					}
					if shape.Type == "response.completed" || shape.Type == "response.failed" || shape.Type == "response.incomplete" {
						terminal = true
					}
				}
				frames = append(frames, Frame{event, payload, raw.String()})
				if len(frames) > limits.Events {
					return nil, errors.New("SSE exceeds event count limit")
				}
				// The Codex backend may keep the HTTP body open after the terminal
				// event. The event, rather than transport EOF, ends the response.
				if terminal {
					return frames, nil
				}
			}
			raw.Reset()
			data = nil
			event = ""
			continue
		}
		if strings.HasPrefix(content, ":") {
			continue
		}
		key, value, ok := strings.Cut(content, ":")
		if !ok {
			return nil, errors.New("malformed SSE field")
		}
		value = strings.TrimPrefix(value, " ")
		switch key {
		case "event":
			event = value
		case "data":
			data = append(data, value)
		case "id", "retry":
		default:
			return nil, errors.New("unsupported SSE field")
		}
	}
}

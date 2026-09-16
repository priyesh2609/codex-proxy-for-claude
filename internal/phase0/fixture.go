package phase0

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

func (result *Result) redact(r *Redactor) error {
	fixtures := []*Fixture{&result.Catalog}
	for i := range result.Turns {
		fixtures = append(fixtures, &result.Turns[i])
	}
	// Discover all secrets before rendering anything, including earlier echoes of later fields.
	for _, f := range fixtures {
		discoverHeaders(r, f.Request.Headers)
		discoverHeaders(r, f.ResponseHeaders)
		for _, b := range []string{f.Request.BodyJSON, f.BodyJSON, f.CompletedOutputJSON} {
			if b != "" {
				if err := r.DiscoverJSON([]byte(b)); err != nil {
					return err
				}
			}
		}
		for _, frame := range f.SSE {
			if frame.Data != "[DONE]" {
				if err := r.DiscoverJSON([]byte(frame.Data)); err != nil {
					return err
				}
			}
		}
	}
	for _, f := range fixtures {
		f.Request.URL = r.Text(f.Request.URL)
		for _, headers := range []map[string]string{f.Request.Headers, f.ResponseHeaders} {
			for key, value := range headers {
				if class := secretClass(key); class != "" {
					headers[key] = class
				} else {
					headers[key] = r.Text(value)
				}
			}
		}
		for _, p := range []*string{&f.Request.BodyJSON, &f.BodyJSON, &f.CompletedOutputJSON} {
			if *p != "" {
				b, err := r.JSON([]byte(*p))
				if err != nil {
					return err
				}
				*p = string(b)
			}
		}
		for _, p := range []*json.RawMessage{&f.Usage, &f.Completion} {
			if len(*p) > 0 {
				b, err := r.JSON(*p)
				if err != nil {
					return err
				}
				*p = b
			}
		}
		for i := range f.SSE {
			frame := &f.SSE[i]
			old := frame.Data
			if old != "[DONE]" {
				b, err := r.JSON([]byte(old))
				if err != nil {
					return err
				}
				frame.Data = string(b)
			}
			// Raw retains frame layout. JSON escaping of secrets is covered by replacing
			// each data line using the corresponding already-redacted payload line.
			lines := strings.Split(frame.Raw, "\n")
			dataLines := strings.Split(frame.Data, "\n")
			index := 0
			for j, line := range lines {
				if strings.HasPrefix(line, "data:") {
					if index >= len(dataLines) {
						return errors.New("SSE data line mismatch")
					}
					prefix := "data:"
					if strings.HasPrefix(line, "data: ") {
						prefix += " "
					}
					suffix := ""
					if strings.HasSuffix(line, "\r") {
						suffix = "\r"
					}
					lines[j] = prefix + dataLines[index] + suffix
					index++
				} else {
					lines[j] = r.Text(line)
				}
			}
			frame.Raw = strings.Join(lines, "\n")
			frame.Event = r.Text(frame.Event)
		}
	}
	return nil
}

// Files serializes only already-redacted captures, with stable struct/map ordering.
// BodyJSON is a JSON string: decoding it recovers exact bytes except secret substitutions.
func (result *Result) Files() (map[string][]byte, error) {
	files := map[string][]byte{}
	add := func(name string, value any) error {
		b, err := json.MarshalIndent(value, "", "  ")
		if err != nil {
			return err
		}
		files[name] = append(b, '\n')
		return nil
	}
	if err := add("model-catalog.http.json", result.Catalog); err != nil {
		return nil, err
	}
	for i, f := range result.Turns {
		if err := add(fmt.Sprintf("responses-turn%d.http.json", i+1), f); err != nil {
			return nil, err
		}
	}
	summary := struct {
		SchemaVersion               int    `json:"schema_version"`
		Subscription                string `json:"subscription"`
		Refresh                     string `json:"refresh"`
		Turns                       int    `json:"turns"`
		CacheKeyRelation            string `json:"prompt_cache_key_relation"`
		NonemptyEncryptedContinuity bool   `json:"nonempty_encrypted_continuity_observed"`
	}{SchemaVersion: 1, Subscription: result.Catalog.Subscription, Refresh: result.Refresh, Turns: len(result.Turns), CacheKeyRelation: result.CacheKeyRelation}
	for _, turn := range result.Turns {
		summary.NonemptyEncryptedContinuity = summary.NonemptyEncryptedContinuity || turn.NonemptyEncryptedContinuity
	}
	if err := add("capture-summary.json", summary); err != nil {
		return nil, err
	}
	return files, nil
}

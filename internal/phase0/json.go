package phase0

import (
	"encoding/json"
	"errors"
)

type jsonSpan struct {
	start, end int
	key, value string
	isKey      bool
	object     int
}

// walkJSON records byte ranges without remarshal so field order and whitespace survive.
// It rejects duplicate object keys at every depth, avoiding ambiguous auth and requests.
func walkJSON(b []byte) (fields, strings []jsonSpan, err error) {
	if !json.Valid(b) {
		return nil, nil, errors.New("invalid JSON")
	}
	i := 0
	space := func() {
		for i < len(b) && (b[i] == ' ' || b[i] == '\n' || b[i] == '\r' || b[i] == '\t') {
			i++
		}
	}
	readString := func() jsonSpan {
		start := i
		i++
		for b[i] != '"' {
			if b[i] == '\\' {
				i++
			}
			i++
		}
		i++
		var s string
		_ = json.Unmarshal(b[start:i], &s)
		return jsonSpan{start: start, end: i, value: s}
	}
	var visit func() error
	visit = func() error {
		space()
		switch b[i] {
		case '{':
			object := i
			i++
			space()
			seen := map[string]bool{}
			for b[i] != '}' {
				keySpan := readString()
				keySpan.isKey = true
				keySpan.object = object
				strings = append(strings, keySpan)
				key := keySpan.value
				if seen[key] {
					return errors.New("duplicate JSON field")
				}
				seen[key] = true
				space()
				i++
				space()
				start := i
				if err := visit(); err != nil {
					return err
				}
				fields = append(fields, jsonSpan{start: start, end: i, key: key})
				space()
				if b[i] == ',' {
					i++
					space()
				}
			}
			i++
		case '[':
			i++
			space()
			for b[i] != ']' {
				if err := visit(); err != nil {
					return err
				}
				space()
				if b[i] == ',' {
					i++
					space()
				}
			}
			i++
		case '"':
			strings = append(strings, readString())
		default:
			for i < len(b) && b[i] != ',' && b[i] != ']' && b[i] != '}' && b[i] != ' ' && b[i] != '\n' && b[i] != '\r' && b[i] != '\t' {
				i++
			}
		}
		return nil
	}
	err = visit()
	return
}

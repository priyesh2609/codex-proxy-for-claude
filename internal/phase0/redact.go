package phase0

import (
	"bytes"
	"encoding/json"
	"errors"
	"regexp"
	"sort"
	"strings"
)

type Redactor struct{ secrets map[string]string }

func NewRedactor(a *Auth) *Redactor {
	r := &Redactor{secrets: map[string]string{}}
	if a != nil {
		for _, v := range append([]string{a.access, a.refresh, a.id, a.account}, a.extraSecrets...) {
			r.Add(v, "[REDACTED]")
		}
	}
	return r
}
func (r *Redactor) Add(value, placeholder string) {
	if value != "" {
		r.secrets[value] = placeholder
	}
}
func secretClass(key string) string {
	k := strings.ToLower(strings.NewReplacer("-", "", "_", "", ".", "").Replace(key))
	switch {
	case strings.Contains(k, "encryptedcontent") || k == "xcodexturnstate":
		return "[REDACTED_ENCRYPTED_CONTENT]"
	case k == "sessionid" || k == "threadid" || k == "promptcachekey":
		return "[REDACTED_SESSION_ID]"
	case strings.Contains(k, "accesstoken") || strings.Contains(k, "refreshtoken") || strings.Contains(k, "idtoken") || strings.Contains(k, "accountid") || strings.Contains(k, "workspaceid") || strings.Contains(k, "organizationid") || k == "safetyidentifier" || strings.Contains(k, "cookie") || k == "authorization" || k == "apikey":
		return "[REDACTED]"
	}
	return ""
}

var bearerPattern = regexp.MustCompile(`(?i)Bearer[ \t]+[^\s"'<>;,]+`)
var jwtPattern = regexp.MustCompile(`eyJ[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+`)

func (r *Redactor) Text(s string) string {
	keys := make([]string, 0, len(r.secrets))
	for k := range r.secrets {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if len(keys[i]) == len(keys[j]) {
			return keys[i] < keys[j]
		}
		return len(keys[i]) > len(keys[j])
	})
	for _, k := range keys {
		s = strings.ReplaceAll(s, k, r.secrets[k])
	}
	s = bearerPattern.ReplaceAllString(s, "Bearer [REDACTED]")
	return jwtPattern.ReplaceAllString(s, "[REDACTED]")
}
func (r *Redactor) DiscoverJSON(b []byte) error {
	fields, _, err := walkJSON(b)
	if err != nil {
		return err
	}
	for _, f := range fields {
		if class := secretClass(f.key); class != "" {
			_, values, e := walkJSON(b[f.start:f.end])
			if e != nil {
				return e
			}
			for _, v := range values {
				if !v.isKey {
					r.Add(v.value, class)
				}
			}
		}
	}
	return nil
}
func (r *Redactor) JSON(b []byte) ([]byte, error) {
	if err := r.DiscoverJSON(b); err != nil {
		return nil, err
	}
	_, values, err := walkJSON(b)
	if err != nil {
		return nil, err
	}
	type replacement struct {
		start, end int
		value      []byte
	}
	var edits []replacement
	keys := map[int]map[string]bool{}
	for _, v := range values {
		next := r.Text(v.value)
		if v.isKey {
			if keys[v.object] == nil {
				keys[v.object] = map[string]bool{}
			}
			if keys[v.object][next] {
				return nil, errors.New("redaction would create duplicate JSON keys")
			}
			keys[v.object][next] = true
		}
		if next != v.value {
			encoded, _ := json.Marshal(next)
			edits = append(edits, replacement{v.start, v.end, encoded})
		}
	}
	sort.SliceStable(edits, func(i, j int) bool {
		if edits[i].start == edits[j].start {
			return edits[i].end > edits[j].end
		}
		return edits[i].start < edits[j].start
	})
	var out bytes.Buffer
	pos := 0
	for _, e := range edits {
		if e.start < pos {
			continue
		}
		out.Write(b[pos:e.start])
		out.Write(e.value)
		pos = e.end
	}
	out.Write(b[pos:])
	return out.Bytes(), nil
}

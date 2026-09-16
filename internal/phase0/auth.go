package phase0

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/url"
	"os"
	"strings"
)

const MaxAuthBytes = 1 << 20

type Auth struct {
	access, refresh, id, account string
	extraSecrets                 []string
}

func (*Auth) String() string               { return "[REDACTED_AUTH]" }
func (*Auth) GoString() string             { return "[REDACTED_AUTH]" }
func (*Auth) MarshalJSON() ([]byte, error) { return []byte(`"[REDACTED_AUTH]"`), nil }

// Reject credential occurrences in all noncredential inputs before filesystem
// output or network activity. URL decoding covers percent-escaped option values.
func rejectCredentialMaterial(a *Auth, values ...string) error {
	if a == nil {
		return errors.New("auth input required")
	}
	secrets := append([]string{a.access, a.refresh, a.id, a.account}, a.extraSecrets...)
	for _, value := range values {
		decoded, _ := url.QueryUnescape(value)
		for _, secret := range secrets {
			if secret != "" && (strings.Contains(value, secret) || strings.Contains(decoded, secret)) {
				return errors.New("credential material is prohibited in capture options")
			}
		}
	}
	return nil
}

func ParseAuth(b []byte) (*Auth, error) {
	invalid := errors.New("invalid ChatGPT auth input")
	if len(b) > MaxAuthBytes {
		return nil, errors.New("auth input exceeds byte limit")
	}
	if _, _, err := walkJSON(b); err != nil {
		return nil, invalid
	}
	var wire struct {
		Mode   string  `json:"auth_mode"`
		APIKey *string `json:"OPENAI_API_KEY"`
		Tokens struct {
			Access  string `json:"access_token"`
			Refresh string `json:"refresh_token"`
			ID      string `json:"id_token"`
			Account string `json:"account_id"`
		} `json:"tokens"`
		LastRefresh string `json:"last_refresh"`
	}
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	if d.Decode(&wire) != nil {
		return nil, invalid
	}
	if wire.Mode != "" && wire.Mode != "chatgpt" || wire.APIKey != nil {
		return nil, invalid
	}
	for _, v := range []string{wire.Tokens.Access, wire.Tokens.Refresh, wire.Tokens.ID, wire.Tokens.Account} {
		if strings.TrimSpace(v) == "" || strings.ContainsAny(v, "\r\n\t ") {
			return nil, invalid
		}
	}
	a := &Auth{access: wire.Tokens.Access, refresh: wire.Tokens.Refresh, id: wire.Tokens.ID, account: wire.Tokens.Account}
	// JWT claims are used solely to discover additional identifiers for redaction.
	for _, token := range []string{a.access, a.id} {
		parts := strings.Split(token, ".")
		if len(parts) == 3 {
			if claims, e := base64.RawURLEncoding.DecodeString(parts[1]); e == nil {
				fields, _, e := walkJSON(claims)
				if e == nil {
					for _, f := range fields {
						if secretClass(f.key) != "" {
							var v string
							if json.Unmarshal(claims[f.start:f.end], &v) == nil && v != "" {
								a.extraSecrets = append(a.extraSecrets, v)
							}
						}
					}
				}
			}
		}
	}
	return a, nil
}

func ReadAuthFile(path string) (*Auth, error) {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return nil, errors.New("auth input must be an accessible regular file")
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, errors.New("cannot read auth input")
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, MaxAuthBytes+1))
	if err != nil {
		return nil, errors.New("cannot read auth input")
	}
	return ParseAuth(b)
}

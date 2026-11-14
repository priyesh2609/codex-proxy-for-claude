package phase0

import (
	"bytes"
	"codex-proxy-for-claude/internal/credentials"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"golang.org/x/sys/unix"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const MaxAuthBytes = 1 << 20

func (s *probeAuthSource) importPro(ctx context.Context, manager *credentials.Manager) error {
	if manager == nil || s.verify() != nil {
		return ErrProbeRejected
	}
	fields, err := authRawFields(s.bytes)
	if err != nil {
		return ErrProbeRejected
	}
	tokens, err := authRawFields(fields["tokens"])
	if err != nil {
		return ErrProbeRejected
	}
	owned := make([][]byte, 0, 4)
	for _, field := range []string{"access_token", "refresh_token", "id_token", "account_id"} {
		value := tokens[field]
		if len(value) < 3 || value[0] != '"' || value[len(value)-1] != '"' || bytes.ContainsAny(value, "\\\r\n\t ") {
			return ErrProbeRejected
		}
		owned = append(owned, value[1:len(value)-1])
	}
	parts := bytes.Split(owned[2], []byte{'.'})
	if len(parts) != 3 {
		return ErrProbeRejected
	}
	decoded := make([]byte, base64.RawURLEncoding.DecodedLen(len(parts[1])))
	defer clear(decoded)
	n, err := base64.RawURLEncoding.Strict().Decode(decoded, parts[1])
	if err != nil {
		return ErrProbeRejected
	}
	claims, err := authRawFields(decoded[:n])
	if err != nil {
		return ErrProbeRejected
	}
	plan := claims["plan_type"]
	if nested := claims["https://api.openai.com/auth"]; len(nested) > 0 {
		claims, err = authRawFields(nested)
		if err != nil {
			return ErrProbeRejected
		}
		if p := claims["chatgpt_plan_type"]; len(p) > 0 {
			plan = p
		}
	}
	if value, err := strconv.Unquote(string(plan)); err != nil || !probeAcceptedPlan(value) {
		return ErrProbeRejected
	}
	status, err := manager.ImportFile(ctx, credentials.Pro, filepath.Join(s.parent.path, s.name))
	if err != nil || s.verify() != nil || !probeAcceptedPlan(status.Plan) {
		return ErrProbeRejected
	}
	snapshot, err := manager.Snapshot(ctx, credentials.Pro)
	if err != nil {
		return ErrProbeRejected
	}
	defer snapshot.Destroy()
	matched := 1
	for i, value := range [][]byte{snapshot.AccessToken, snapshot.RefreshToken, snapshot.IDToken, snapshot.AccountID} {
		matched &= subtle.ConstantTimeCompare(value, owned[i])
	}
	if matched != 1 || !probeAcceptedPlan(snapshot.Plan) || snapshot.Generation != 1 || snapshot.Status != credentials.StatusOK || s.verify() != nil {
		return ErrProbeRejected
	}
	return nil
}

// probeAcceptedPlan is the Codex plan allowed into the Phase 0 Pro phase.
// The owner ruled (R54) that a business-plan login may stand in for Pro; the
// import still lands only in the probe's own isolated Pro slot.
func probeAcceptedPlan(plan string) bool {
	return plan == "pro" || plan == "business"
}

type probeAuthSource struct {
	bytes  []byte
	file   *os.File
	parent *lcDir
	name   string
	stat   unix.Stat_t
	digest [sha256.Size]byte
}

func openProbeAuth(path string, now time.Time) (*probeAuthSource, error) {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return nil, ErrProbeRejected
	}
	parent, err := lcOpenDir(filepath.Dir(path))
	if err != nil {
		return nil, ErrProbeRejected
	}
	s := &probeAuthSource{parent: parent, name: filepath.Base(path)}
	ok := false
	defer func() {
		if !ok {
			s.Destroy()
		}
	}()
	fd, err := unix.Openat(parent.fd(), s.name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, ErrProbeRejected
	}
	s.file = os.NewFile(uintptr(fd), "pro-auth-source")
	if unix.Fstat(fd, &s.stat) != nil || !validProbeAuthStat(s.stat) {
		return nil, ErrProbeRejected
	}
	s.bytes = make([]byte, int(s.stat.Size))
	if unix.Mlock(s.bytes) != nil {
		return nil, ErrProbeRejected
	}
	if _, err = io.ReadFull(s.file, s.bytes); err != nil || ValidateTokenLifetime(s.bytes, now) != nil {
		return nil, ErrProbeRejected
	}
	s.digest = sha256.Sum256(s.bytes)
	if s.verify() != nil {
		return nil, ErrProbeRejected
	}
	ok = true
	return s, nil
}

func validProbeAuthStat(s unix.Stat_t) bool {
	return s.Mode&unix.S_IFMT == unix.S_IFREG && s.Mode&07777 == 0600 && s.Uid == uint32(os.Geteuid()) && s.Nlink == 1 && s.Size > 0 && s.Size <= MaxAuthBytes
}

func (s *probeAuthSource) verify() error {
	if s == nil || s.file == nil || s.parent == nil || s.parent.check() != nil {
		return ErrProbeRejected
	}
	var held unix.Stat_t
	if unix.Fstat(int(s.file.Fd()), &held) != nil || !validProbeAuthStat(held) || held.Dev != s.stat.Dev || held.Ino != s.stat.Ino || held.Size != s.stat.Size {
		return ErrProbeRejected
	}
	fd, err := unix.Openat(s.parent.fd(), s.name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC|unix.O_NONBLOCK, 0)
	if err != nil {
		return ErrProbeRejected
	}
	f := os.NewFile(uintptr(fd), "pro-auth-recheck")
	defer f.Close()
	var current unix.Stat_t
	if unix.Fstat(fd, &current) != nil || !validProbeAuthStat(current) || current.Dev != s.stat.Dev || current.Ino != s.stat.Ino || current.Size != s.stat.Size {
		return ErrProbeRejected
	}
	b := make([]byte, int(current.Size))
	defer clear(b)
	if _, err = io.ReadFull(f, b); err != nil || sha256.Sum256(b) != s.digest {
		return ErrProbeRejected
	}
	return nil
}

func (s *probeAuthSource) Destroy() {
	if s != nil {
		clear(s.bytes)
		if len(s.bytes) > 0 {
			_ = unix.Munlock(s.bytes)
		}
		s.bytes = nil
		if s.file != nil {
			_ = s.file.Close()
			s.file = nil
		}
		if s.parent != nil {
			s.parent.close()
			s.parent = nil
		}
		clear(s.digest[:])
	}
}

// ValidateTokenLifetime consumes a borrowed auth document without retaining it.
func ValidateTokenLifetime(document []byte, now time.Time) error {
	if len(document) > MaxAuthBytes || !json.Valid(document) {
		return ErrProbeRejected
	}
	fields, err := authRawFields(document)
	if err != nil {
		return ErrProbeRejected
	}
	tokens, err := authRawFields(fields["tokens"])
	if err != nil {
		return ErrProbeRejected
	}
	encoded := tokens["access_token"]
	if len(encoded) < 3 || encoded[0] != '"' || encoded[len(encoded)-1] != '"' || bytes.ContainsRune(encoded, '\\') {
		return ErrProbeRejected
	}
	parts := bytes.Split(encoded[1:len(encoded)-1], []byte{'.'})
	if len(parts) != 3 || len(parts[0]) == 0 || len(parts[1]) == 0 || len(parts[2]) == 0 {
		return ErrProbeRejected
	}
	payload := make([]byte, base64.RawURLEncoding.DecodedLen(len(parts[1])))
	defer clear(payload)
	n, err := base64.RawURLEncoding.Strict().Decode(payload, parts[1])
	if err != nil {
		return ErrProbeRejected
	}
	claims, err := authRawFields(payload[:n])
	if err != nil {
		return ErrProbeRejected
	}
	exp := claims["exp"]
	if len(exp) == 0 || len(exp) > 19 {
		return ErrProbeRejected
	}
	var seconds int64
	for _, c := range exp {
		if c < '0' || c > '9' || seconds > (1<<63-1-int64(c-'0'))/10 {
			return ErrProbeRejected
		}
		seconds = seconds*10 + int64(c-'0')
	}
	if seconds < now.Unix()+1200 {
		return ErrProbeRejected
	}
	return nil
}

// authRawFields parses only structure and object keys. Secret string values are
// borrowed spans in the caller's buffer; no immutable token string is created.
func authRawFields(b []byte) (map[string][]byte, error) {
	if !json.Valid(b) {
		return nil, ErrProbeRejected
	}
	i := 0
	space := func() {
		for i < len(b) && (b[i] == ' ' || b[i] == '\n' || b[i] == '\r' || b[i] == '\t') {
			i++
		}
	}
	str := func() []byte {
		start := i
		i++
		for b[i] != '"' {
			if b[i] == '\\' {
				i++
			}
			i++
		}
		i++
		return b[start:i]
	}
	var parse func(int) (map[string][]byte, error)
	parse = func(depth int) (map[string][]byte, error) {
		if depth > 64 {
			return nil, ErrProbeRejected
		}
		space()
		switch b[i] {
		case '{':
			i++
			space()
			fields := map[string][]byte{}
			for b[i] != '}' {
				key, err := strconv.Unquote(string(str()))
				if err != nil {
					return nil, ErrProbeRejected
				}
				if _, exists := fields[key]; exists {
					return nil, ErrProbeRejected
				}
				space()
				i++
				space()
				start := i
				if _, err = parse(depth + 1); err != nil {
					return nil, err
				}
				fields[key] = b[start:i]
				space()
				if b[i] == ',' {
					i++
					space()
				}
			}
			i++
			return fields, nil
		case '[':
			i++
			space()
			for b[i] != ']' {
				if _, err := parse(depth + 1); err != nil {
					return nil, err
				}
				space()
				if b[i] == ',' {
					i++
					space()
				}
			}
			i++
		case '"':
			str()
		default:
			for i < len(b) && !bytes.ContainsRune([]byte(",}] \r\n\t"), rune(b[i])) {
				i++
			}
		}
		return nil, nil
	}
	fields, err := parse(0)
	if err != nil || fields == nil {
		return nil, ErrProbeRejected
	}
	return fields, nil
}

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

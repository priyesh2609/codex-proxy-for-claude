package credentials

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"strings"
	"time"
	"unicode"
)

const maxAuthBytes = 1 << 20

func (m *Manager) ImportFile(ctx context.Context, subscription Subscription, path string) (Status, error) {
	if err := validateSubscription(subscription); err != nil {
		return Status{}, err
	}
	raw, err := readSource(path)
	if err != nil {
		return Status{}, err
	}
	defer zero(raw)
	sourceDigest := sha256.Sum256(raw)
	parsed, err := parseAuth(raw)
	if err != nil {
		return Status{}, err
	}
	defer parsed.Destroy()
	fingerprint := accountFingerprint(parsed.AccountID)
	payload := credentialPayload{
		AccessToken:  string(parsed.AccessToken),
		RefreshToken: string(parsed.RefreshToken),
		IDToken:      string(parsed.IDToken),
		AccountID:    string(parsed.AccountID),
	}
	nonce, ciphertext, err := m.encrypt(subscription, payload)
	if err != nil {
		return Status{}, err
	}
	defer zero(nonce)
	defer zero(ciphertext)

	tx, err := m.database.BeginTx(ctx, &sql.TxOptions{})
	if err != nil {
		return Status{}, errors.New("begin credential import")
	}
	defer tx.Rollback()
	var existingSubscription string
	err = tx.QueryRowContext(ctx, "SELECT subscription FROM encrypted_credentials WHERE source_digest = ?", sourceDigest[:]).Scan(&existingSubscription)
	if err == nil {
		return Status{}, ErrDuplicateCredential
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return Status{}, errors.New("check credential source digest")
	}
	err = tx.QueryRowContext(ctx, "SELECT subscription FROM encrypted_credentials WHERE account_fingerprint = ?", fingerprint[:]).Scan(&existingSubscription)
	if err == nil && existingSubscription != string(subscription) {
		return Status{}, ErrDuplicateCredential
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return Status{}, errors.New("check credential account fingerprint")
	}

	now := time.Now().UTC().Format(time.RFC3339Nano)
	_, err = tx.ExecContext(ctx, `
INSERT INTO encrypted_credentials(
  subscription, envelope_version, schema_version, nonce, ciphertext,
  source_digest, account_fingerprint, plan, status, generation, created_at, updated_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, 1, ?, ?)
ON CONFLICT(subscription) DO UPDATE SET
  envelope_version = excluded.envelope_version,
  schema_version = excluded.schema_version,
  nonce = excluded.nonce,
  ciphertext = excluded.ciphertext,
  source_digest = excluded.source_digest,
  account_fingerprint = excluded.account_fingerprint,
  plan = excluded.plan,
  status = excluded.status,
  generation = encrypted_credentials.generation + 1,
  updated_at = excluded.updated_at`,
		subscription, envelopeVersion, schemaVersion, nonce, ciphertext,
		sourceDigest[:], fingerprint[:], parsed.Plan, StatusOK, now, now)
	if err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "unique") {
			return Status{}, ErrDuplicateCredential
		}
		return Status{}, errors.New("persist encrypted credential")
	}
	var generation int64
	if err := tx.QueryRowContext(ctx, "SELECT generation FROM encrypted_credentials WHERE subscription = ?", subscription).Scan(&generation); err != nil {
		return Status{}, errors.New("read imported credential generation")
	}
	_, err = tx.ExecContext(ctx, `
INSERT INTO subscription_state(name, onboarded, auth_generation, plan, updated_at)
VALUES (?, 1, ?, ?, ?)
ON CONFLICT(name) DO UPDATE SET
  onboarded = 1,
  auth_generation = excluded.auth_generation,
  plan = excluded.plan,
  updated_at = excluded.updated_at`, subscription, generation, parsed.Plan, now)
	if err != nil {
		return Status{}, errors.New("update subscription credential state")
	}
	if err := tx.Commit(); err != nil {
		return Status{}, errors.New("commit credential import")
	}
	encoded := hex.EncodeToString(fingerprint[:])[:12]
	return Status{
		Subscription:       subscription,
		Plan:               parsed.Plan,
		Status:             StatusOK,
		Generation:         generation,
		AccountFingerprint: encoded,
	}, nil
}

func readSource(path string) ([]byte, error) {
	before, err := os.Lstat(path)
	if err != nil || !before.Mode().IsRegular() || before.Mode()&os.ModeSymlink != 0 {
		return nil, errors.New("auth input must be an accessible regular file")
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, errors.New("cannot read auth input")
	}
	defer file.Close()
	opened, err := file.Stat()
	if err != nil || !os.SameFile(before, opened) {
		return nil, errors.New("auth input changed while opening")
	}
	raw, err := io.ReadAll(io.LimitReader(file, maxAuthBytes+1))
	if err != nil {
		zero(raw)
		return nil, errors.New("cannot read auth input")
	}
	after, err := os.Lstat(path)
	if err != nil || !os.SameFile(opened, after) {
		zero(raw)
		return nil, errors.New("auth input changed while reading")
	}
	if len(raw) > maxAuthBytes {
		zero(raw)
		return nil, errors.New("auth input exceeds byte limit")
	}
	return raw, nil
}

func parseAuth(raw []byte) (*Credential, error) {
	if err := rejectDuplicateKeys(raw); err != nil {
		return nil, ErrInvalidCredential
	}
	var wire struct {
		Mode   string           `json:"auth_mode"`
		APIKey *json.RawMessage `json:"OPENAI_API_KEY"`
		Tokens struct {
			Access  string `json:"access_token"`
			Refresh string `json:"refresh_token"`
			ID      string `json:"id_token"`
			Account string `json:"account_id"`
		} `json:"tokens"`
	}
	// Codex adds auth.json members over time (0.165 added tokens.login_owner_id
	// and tokens.oauth_provenance), so members other than the ones above are
	// skipped, never decoded or persisted. Duplicates anywhere are still
	// rejected by rejectDuplicateKeys above, including case-variant duplicates
	// of the members this struct decodes.
	decoder := json.NewDecoder(bytes.NewReader(raw))
	if err := decoder.Decode(&wire); err != nil {
		return nil, ErrInvalidCredential
	}
	if decoder.Decode(new(any)) != io.EOF || wire.Mode != "chatgpt" {
		return nil, ErrInvalidCredential
	}
	if wire.APIKey != nil && string(*wire.APIKey) != "null" {
		return nil, ErrInvalidCredential
	}
	for _, value := range []string{wire.Tokens.Access, wire.Tokens.Refresh, wire.Tokens.ID, wire.Tokens.Account} {
		if strings.TrimSpace(value) == "" || strings.ContainsAny(value, "\r\n\t ") {
			return nil, ErrInvalidCredential
		}
	}
	return &Credential{
		AccessToken:  []byte(wire.Tokens.Access),
		RefreshToken: []byte(wire.Tokens.Refresh),
		IDToken:      []byte(wire.Tokens.ID),
		AccountID:    []byte(wire.Tokens.Account),
		Plan:         planFromJWT(wire.Tokens.ID),
	}, nil
}

// keyScope says how strictly visitJSONValue compares an object's member names.
type keyScope int

const (
	// exactKeys rejects only identical duplicate names (after JSON
	// unescaping). It applies to every object parseAuth skips, so a future
	// Codex member holding {"version": 1, "Version": 2} still imports.
	exactKeys keyScope = iota
	// rootKeys and tokensKeys are the two objects parseAuth decodes into
	// struct fields. encoding/json matches names to fields case-insensitively,
	// so a later "openai_api_key": null would silently overwrite an earlier
	// "OPENAI_API_KEY": "sk-..." and pass the API-key guard. These scopes
	// therefore compare names folded the way encoding/json folds them.
	rootKeys
	tokensKeys
)

func rejectDuplicateKeys(raw []byte) error {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	return visitJSONValue(decoder, rootKeys)
}

func visitJSONValue(decoder *json.Decoder, scope keyScope) error {
	token, err := decoder.Token()
	if err != nil {
		return err
	}
	delimiter, ok := token.(json.Delim)
	if !ok {
		return nil
	}
	switch delimiter {
	case '{':
		seen := make(map[string]struct{})
		for decoder.More() {
			keyToken, err := decoder.Token()
			if err != nil {
				return err
			}
			key, ok := keyToken.(string)
			if !ok {
				return errors.New("invalid object key")
			}
			if scope != exactKeys {
				key = foldJSONKey(key)
			}
			if _, exists := seen[key]; exists {
				return errors.New("duplicate object key")
			}
			seen[key] = struct{}{}
			child := exactKeys
			if scope == rootKeys && key == foldedTokensKey {
				child = tokensKeys
			}
			if err := visitJSONValue(decoder, child); err != nil {
				return err
			}
		}
	case '[':
		for decoder.More() {
			if err := visitJSONValue(decoder, exactKeys); err != nil {
				return err
			}
		}
	default:
		return errors.New("unexpected delimiter")
	}
	_, err = decoder.Token()
	return err
}

var foldedTokensKey = foldJSONKey("tokens")

// foldJSONKey returns the name encoding/json uses to match an object member to
// a struct field when no field matches exactly: every rune becomes the
// smallest rune in its Unicode simple case-folding orbit. Two names fold
// equal exactly when strings.EqualFold reports them equal, so "KEY", "key"
// and "\u212aEY" (Kelvin sign) all reach the same field.
func foldJSONKey(key string) string {
	var folded strings.Builder
	folded.Grow(len(key))
	for _, r := range key {
		smallest := r
		for next := unicode.SimpleFold(r); next != r; next = unicode.SimpleFold(next) {
			smallest = min(smallest, next)
		}
		folded.WriteRune(smallest)
	}
	return folded.String()
}

func planFromJWT(token string) string {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return ""
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return ""
	}
	defer zero(payload)
	var claims struct {
		Auth struct {
			Plan string `json:"chatgpt_plan_type"`
		} `json:"https://api.openai.com/auth"`
		Plan string `json:"plan_type"`
	}
	if json.Unmarshal(payload, &claims) != nil {
		return ""
	}
	if claims.Auth.Plan != "" {
		return safePlan(claims.Auth.Plan)
	}
	return safePlan(claims.Plan)
}

func safePlan(plan string) string {
	if plan == "" || len(plan) > 64 || strings.TrimSpace(plan) != plan {
		return ""
	}
	for _, character := range plan {
		if unicode.IsControl(character) {
			return ""
		}
	}
	return plan
}

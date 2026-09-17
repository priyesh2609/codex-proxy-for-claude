package credentials

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"time"

	"codex-proxy-for-claude/internal/store"
)

type Subscription string

const (
	Pro        Subscription = "pro"
	Enterprise Subscription = "enterprise"

	StatusOK          = "ok"
	StatusNeedsReauth = "needs-reauth"
	StatusPending     = "pending"

	envelopeVersion = 1
	schemaVersion   = 1
	aadDomain       = "codex-proxy-for-claude/credentials"
)

var (
	ErrNotImported         = errors.New("credentials not imported")
	ErrDuplicateCredential = errors.New("credential already imported")
	ErrInvalidCredential   = errors.New("invalid ChatGPT credential input")
	ErrGenerationChanged   = errors.New("credential generation changed")
	ErrStateChanged        = errors.New("credential state changed")
)

type Credential struct {
	Subscription Subscription
	AccessToken  []byte
	RefreshToken []byte
	IDToken      []byte
	AccountID    []byte
	Plan         string
	Status       string
	Generation   int64
}

func (c *Credential) Destroy() {
	if c == nil {
		return
	}
	zero(c.AccessToken)
	zero(c.RefreshToken)
	zero(c.IDToken)
	zero(c.AccountID)
}

func (Credential) String() string               { return "[REDACTED_CREDENTIAL]" }
func (Credential) GoString() string             { return "[REDACTED_CREDENTIAL]" }
func (Credential) MarshalJSON() ([]byte, error) { return []byte(`"[REDACTED_CREDENTIAL]"`), nil }

type Status struct {
	Subscription       Subscription
	Plan               string
	Status             string
	Generation         int64
	AccountFingerprint string
}

type Manager struct {
	database *store.Store
	key      []byte
	dataDir  string
}

func Open(ctx context.Context, database *store.Store, dataDir string) (*Manager, error) {
	if database == nil {
		return nil, errors.New("credential store unavailable")
	}
	var count int
	if err := database.QueryRowContext(ctx, "SELECT count(*) FROM encrypted_credentials").Scan(&count); err != nil {
		return nil, errors.New("inspect encrypted credential store")
	}
	absoluteDataDir, err := filepath.Abs(dataDir)
	if err != nil {
		return nil, errors.New("resolve credential data directory")
	}
	key, err := loadOrCreateKey(absoluteDataDir, count > 0)
	if err != nil {
		return nil, err
	}
	manager := &Manager{database: database, key: key, dataDir: absoluteDataDir}
	rows, err := database.QueryContext(ctx, "SELECT subscription FROM encrypted_credentials ORDER BY subscription")
	if err != nil {
		zero(key)
		return nil, errors.New("inspect encrypted credential rows")
	}
	var subscriptions []Subscription
	for rows.Next() {
		var subscription string
		if err := rows.Scan(&subscription); err != nil {
			_ = rows.Close()
			zero(key)
			return nil, errors.New("inspect encrypted credential rows")
		}
		subscriptions = append(subscriptions, Subscription(subscription))
	}
	rowErr := rows.Err()
	_ = rows.Close()
	if rowErr != nil {
		zero(key)
		return nil, errors.New("inspect encrypted credential rows")
	}
	for _, subscription := range subscriptions {
		credential, err := manager.Snapshot(ctx, subscription)
		if err != nil {
			zero(key)
			return nil, fmt.Errorf("validate encrypted credential for %s: authentication failed", subscription)
		}
		credential.Destroy()
	}
	return manager, nil
}

func (m *Manager) Snapshot(ctx context.Context, subscription Subscription) (*Credential, error) {
	if err := validateSubscription(subscription); err != nil {
		return nil, err
	}
	var envelope, schema int
	var nonce, ciphertext []byte
	var plan, status string
	var generation int64
	err := m.database.QueryRowContext(ctx, `
SELECT envelope_version, schema_version, nonce, ciphertext, coalesce(plan, ''), status, generation
FROM encrypted_credentials WHERE subscription = ?`, subscription).Scan(
		&envelope, &schema, &nonce, &ciphertext, &plan, &status, &generation,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotImported
	}
	if err != nil {
		return nil, errors.New("load encrypted credential")
	}
	plaintext, err := m.decrypt(subscription, envelope, schema, nonce, ciphertext)
	zero(nonce)
	zero(ciphertext)
	if err != nil {
		return nil, errors.New("decrypt credential: authentication failed")
	}
	defer zero(plaintext)
	var payload credentialPayload
	decoder := json.NewDecoder(bytesReader(plaintext))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&payload); err != nil {
		return nil, errors.New("decode encrypted credential")
	}
	if payload.AccessToken == "" || payload.RefreshToken == "" || payload.IDToken == "" || payload.AccountID == "" {
		return nil, errors.New("decode encrypted credential")
	}
	return &Credential{
		Subscription: subscription,
		AccessToken:  []byte(payload.AccessToken),
		RefreshToken: []byte(payload.RefreshToken),
		IDToken:      []byte(payload.IDToken),
		AccountID:    []byte(payload.AccountID),
		Plan:         plan,
		Status:       status,
		Generation:   generation,
	}, nil
}

func (m *Manager) Statuses(ctx context.Context) ([]Status, error) {
	statuses := make([]Status, 0, 2)
	for _, subscription := range []Subscription{Pro, Enterprise} {
		var status Status
		status.Subscription = subscription
		var fingerprint []byte
		err := m.database.QueryRowContext(ctx, `
SELECT coalesce(plan, ''), status, generation, account_fingerprint
FROM encrypted_credentials WHERE subscription = ?`, subscription).Scan(
			&status.Plan, &status.Status, &status.Generation, &fingerprint,
		)
		if errors.Is(err, sql.ErrNoRows) {
			status.Status = StatusPending
			statuses = append(statuses, status)
			continue
		}
		if err != nil {
			return nil, errors.New("read credential status")
		}
		encoded := hex.EncodeToString(fingerprint)
		if len(encoded) > 12 {
			encoded = encoded[:12]
		}
		status.AccountFingerprint = encoded
		zero(fingerprint)
		statuses = append(statuses, status)
	}
	return statuses, nil
}

func (m *Manager) MarkNeedsReauth(ctx context.Context, subscription Subscription) error {
	return m.markStatus(ctx, subscription, StatusNeedsReauth)
}

func (m *Manager) MarkNeedsReauthIfGeneration(ctx context.Context, subscription Subscription, expectedGeneration int64) error {
	if err := validateSubscription(subscription); err != nil {
		return err
	}
	result, err := m.database.ExecContext(ctx, `
UPDATE encrypted_credentials SET status = ?, updated_at = ?
WHERE subscription = ? AND generation = ?`,
		StatusNeedsReauth, time.Now().UTC().Format(time.RFC3339Nano), subscription, expectedGeneration)
	if err != nil {
		return errors.New("update credential status")
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return errors.New("update credential status")
	}
	if changed == 1 {
		return nil
	}
	var generation int64
	if err := m.database.QueryRowContext(ctx,
		"SELECT generation FROM encrypted_credentials WHERE subscription = ?", subscription,
	).Scan(&generation); errors.Is(err, sql.ErrNoRows) {
		return ErrNotImported
	} else if err != nil {
		return errors.New("inspect credential generation")
	}
	return ErrGenerationChanged
}

func (m *Manager) MarkNeedsReauthIfState(ctx context.Context, subscription Subscription, expectedGeneration int64, expectedStatus string) error {
	return m.markStatusIfState(ctx, subscription, expectedGeneration, expectedStatus, StatusNeedsReauth)
}

func (m *Manager) MarkOKIfState(ctx context.Context, subscription Subscription, expectedGeneration int64, expectedStatus string) error {
	return m.markStatusIfState(ctx, subscription, expectedGeneration, expectedStatus, StatusOK)
}

func (m *Manager) markStatusIfState(ctx context.Context, subscription Subscription, expectedGeneration int64, expectedStatus, status string) error {
	if err := validateSubscription(subscription); err != nil {
		return err
	}
	if expectedStatus != StatusOK && expectedStatus != StatusNeedsReauth {
		return ErrStateChanged
	}
	result, err := m.database.ExecContext(ctx, `
UPDATE encrypted_credentials SET status = ?, updated_at = ?
WHERE subscription = ? AND generation = ? AND status = ?`,
		status, time.Now().UTC().Format(time.RFC3339Nano), subscription, expectedGeneration, expectedStatus)
	if err != nil {
		return errors.New("update credential status")
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return errors.New("update credential status")
	}
	if changed == 1 {
		return nil
	}
	var exists int
	if err := m.database.QueryRowContext(ctx,
		"SELECT 1 FROM encrypted_credentials WHERE subscription = ?", subscription,
	).Scan(&exists); errors.Is(err, sql.ErrNoRows) {
		return ErrNotImported
	} else if err != nil {
		return errors.New("inspect credential state")
	}
	return ErrStateChanged
}

func (m *Manager) MarkOK(ctx context.Context, subscription Subscription) error {
	return m.markStatus(ctx, subscription, StatusOK)
}

func (m *Manager) markStatus(ctx context.Context, subscription Subscription, status string) error {
	if err := validateSubscription(subscription); err != nil {
		return err
	}
	result, err := m.database.ExecContext(ctx, `
UPDATE encrypted_credentials SET status = ?, updated_at = ? WHERE subscription = ?`,
		status, time.Now().UTC().Format(time.RFC3339Nano), subscription)
	if err != nil {
		return errors.New("update credential status")
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return errors.New("update credential status")
	}
	if changed == 0 {
		return ErrNotImported
	}
	return nil
}

func (m *Manager) UpdateTokens(ctx context.Context, subscription Subscription, expectedGeneration int64, access, refresh, id []byte) (*Credential, error) {
	if err := validateSubscription(subscription); err != nil {
		return nil, err
	}
	if len(access) == 0 || len(refresh) == 0 || len(id) == 0 {
		return nil, ErrInvalidCredential
	}
	current, err := m.Snapshot(ctx, subscription)
	if err != nil {
		return nil, err
	}
	defer current.Destroy()
	if current.Generation != expectedGeneration {
		return nil, ErrGenerationChanged
	}
	payload := credentialPayload{
		AccessToken:  string(access),
		RefreshToken: string(refresh),
		IDToken:      string(id),
		AccountID:    string(current.AccountID),
	}
	nonce, ciphertext, err := m.encrypt(subscription, payload)
	if err != nil {
		return nil, err
	}
	defer zero(nonce)
	defer zero(ciphertext)
	now := time.Now().UTC().Format(time.RFC3339Nano)
	tx, err := m.database.BeginTx(ctx, &sql.TxOptions{})
	if err != nil {
		return nil, errors.New("begin credential update")
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, `
UPDATE encrypted_credentials
SET nonce = ?, ciphertext = ?, status = ?, generation = generation + 1, updated_at = ?
WHERE subscription = ? AND generation = ?`,
		nonce, ciphertext, StatusOK, now, subscription, expectedGeneration)
	if err != nil {
		return nil, errors.New("persist refreshed credential")
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return nil, errors.New("persist refreshed credential")
	}
	if changed != 1 {
		return nil, ErrGenerationChanged
	}
	if _, err := tx.ExecContext(ctx, `
UPDATE subscription_state SET auth_generation = ?, plan = ?, onboarded = 1, updated_at = ?
WHERE name = ?`, expectedGeneration+1, current.Plan, now, subscription); err != nil {
		return nil, errors.New("update subscription credential state")
	}
	if err := tx.Commit(); err != nil {
		return nil, errors.New("commit refreshed credential")
	}
	return m.Snapshot(ctx, subscription)
}

func (m *Manager) encrypt(subscription Subscription, payload credentialPayload) ([]byte, []byte, error) {
	plaintext, err := json.Marshal(payload)
	if err != nil {
		return nil, nil, errors.New("encode credential")
	}
	defer zero(plaintext)
	block, err := aes.NewCipher(m.key)
	if err != nil {
		return nil, nil, errors.New("initialize credential encryption")
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, nil, errors.New("initialize credential encryption")
	}
	nonce := make([]byte, aead.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return nil, nil, errors.New("generate credential nonce")
	}
	ciphertext := aead.Seal(nil, nonce, plaintext, aad(subscription, envelopeVersion, schemaVersion))
	return nonce, ciphertext, nil
}

func (m *Manager) decrypt(subscription Subscription, envelope, schema int, nonce, ciphertext []byte) ([]byte, error) {
	if envelope != envelopeVersion || schema != schemaVersion {
		return nil, errors.New("unsupported credential envelope")
	}
	block, err := aes.NewCipher(m.key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	if len(nonce) != aead.NonceSize() {
		return nil, errors.New("invalid credential nonce")
	}
	return aead.Open(nil, nonce, ciphertext, aad(subscription, envelope, schema))
}

type credentialPayload struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	IDToken      string `json:"id_token"`
	AccountID    string `json:"account_id"`
}

func aad(subscription Subscription, envelope, schema int) []byte {
	return []byte(fmt.Sprintf("%s\x00envelope=%d\x00schema=%d\x00subscription=%s", aadDomain, envelope, schema, subscription))
}

func validateSubscription(subscription Subscription) error {
	if subscription != Pro && subscription != Enterprise {
		return fmt.Errorf("unsupported subscription %q", subscription)
	}
	return nil
}

func accountFingerprint(account []byte) [sha256.Size]byte {
	value := make([]byte, 0, len(aadDomain)+len(account)+16)
	value = append(value, aadDomain...)
	value = append(value, 0)
	value = append(value, "account"...)
	value = append(value, 0)
	value = append(value, account...)
	digest := sha256.Sum256(value)
	zero(value)
	return digest
}

func zero(value []byte) {
	for i := range value {
		value[i] = 0
	}
}

// A tiny local reader avoids retaining another long-lived copy of decrypted
// credential bytes through a bytes.Buffer.
type sliceReader struct {
	value []byte
	off   int
}

func bytesReader(value []byte) *sliceReader { return &sliceReader{value: value} }

func (r *sliceReader) Read(p []byte) (int, error) {
	if r.off >= len(r.value) {
		return 0, io.EOF
	}
	n := copy(p, r.value[r.off:])
	r.off += n
	return n, nil
}

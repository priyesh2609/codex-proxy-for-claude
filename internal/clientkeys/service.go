package clientkeys

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"
	"unicode"

	"codex-proxy-for-claude/internal/store"
)

type Attributes struct {
	User            string
	Device          string
	Application     string
	Label           string
	PinSubscription string
}

type Issued struct {
	Plaintext string `json:"-"`
	ID        string `json:"id"`
	Prefix    string `json:"prefix"`
}

type IssuedSecret struct {
	Bytes      []byte
	ID, Prefix string
}

func (*IssuedSecret) String() string               { return "[REDACTED_CLIENT_KEY]" }
func (*IssuedSecret) GoString() string             { return "[REDACTED_CLIENT_KEY]" }
func (*IssuedSecret) MarshalJSON() ([]byte, error) { return []byte(`"[REDACTED_CLIENT_KEY]"`), nil }
func (s *IssuedSecret) Destroy() {
	if s != nil {
		zero(s.Bytes)
		s.Bytes = nil
	}
}

func (issued Issued) String() string {
	return fmt.Sprintf("Issued{ID:%s Prefix:%s}", issued.ID, issued.Prefix)
}
func (issued Issued) GoString() string { return issued.String() }
func (issued Issued) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		ID     string `json:"id"`
		Prefix string `json:"prefix"`
	}{ID: issued.ID, Prefix: issued.Prefix})
}

type Record struct {
	ID              string `json:"id"`
	Prefix          string `json:"prefix"`
	User            string `json:"user"`
	Device          string `json:"device"`
	Application     string `json:"application"`
	Label           string `json:"label,omitempty"`
	PinSubscription string `json:"pin_subscription,omitempty"`
	CreatedAt       string `json:"created_at"`
	RevokedAt       string `json:"revoked_at,omitempty"`
}

type Service struct {
	database *store.Store
}

func New(database *store.Store) *Service { return &Service{database: database} }

func (s *Service) Issue(ctx context.Context, attributes Attributes) (Issued, error) {
	owned, err := s.IssueSecret(ctx, attributes)
	if err != nil {
		return Issued{}, err
	}
	defer owned.Destroy()
	return Issued{Plaintext: string(owned.Bytes), ID: owned.ID, Prefix: owned.Prefix}, nil
}

func (s *Service) IssueSecret(ctx context.Context, attributes Attributes) (*IssuedSecret, error) {
	attributes.User = strings.TrimSpace(attributes.User)
	attributes.Device = strings.TrimSpace(attributes.Device)
	attributes.Application = strings.TrimSpace(attributes.Application)
	attributes.Label = strings.TrimSpace(attributes.Label)
	if invalidIdentity(attributes.User) || invalidIdentity(attributes.Device) || invalidIdentity(attributes.Application) {
		return nil, errors.New("user, device, and application are required")
	}
	if containsControl(attributes.Label) || len(attributes.Label) > 256 {
		return nil, errors.New("invalid key label")
	}
	if attributes.PinSubscription != "" && attributes.PinSubscription != "pro" && attributes.PinSubscription != "enterprise" {
		return nil, errors.New("pin subscription must be pro or enterprise")
	}
	randomPart, err := secureRandom(24)
	if err != nil {
		return nil, err
	}
	plaintext := make([]byte, 36)
	copy(plaintext, "cdx_")
	base64.RawURLEncoding.Encode(plaintext[4:], randomPart)
	transferred := false
	defer func() {
		if !transferred {
			zero(plaintext)
		}
	}()
	zero(randomPart)
	digest := sha256.Sum256(plaintext)
	idBytes, err := secureRandom(16)
	if err != nil {
		return nil, err
	}
	id := base64.RawURLEncoding.EncodeToString(idBytes)
	zero(idBytes)
	prefix := displayPrefix(digest)
	var pin any
	if attributes.PinSubscription != "" {
		pin = attributes.PinSubscription
	}
	_, err = s.database.ExecContext(ctx, `
INSERT INTO api_keys(id, hash, prefix, user, device, application, label, pin_subscription, created_at, revoked_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, NULL)`,
		id, digest[:], prefix, attributes.User, attributes.Device, attributes.Application,
		attributes.Label, pin, time.Now().UTC().Format(time.RFC3339Nano))
	if err != nil {
		return nil, errors.New("persist client key")
	}
	transferred = true
	return &IssuedSecret{Bytes: plaintext, ID: id, Prefix: prefix}, nil
}

func displayPrefix(digest [sha256.Size]byte) string {
	return "cdx_h_" + hex.EncodeToString(digest[:8])
}

func (s *Service) List(ctx context.Context) ([]Record, error) {
	rows, err := s.database.QueryContext(ctx, `
SELECT id, prefix, user, device, application, label, pin_subscription, created_at, revoked_at
FROM api_keys ORDER BY created_at, id`)
	if err != nil {
		return nil, errors.New("list client keys")
	}
	defer rows.Close()
	var records []Record
	for rows.Next() {
		var record Record
		var pin, revoked sql.NullString
		if err := rows.Scan(
			&record.ID, &record.Prefix, &record.User, &record.Device, &record.Application,
			&record.Label, &pin, &record.CreatedAt, &revoked,
		); err != nil {
			return nil, errors.New("list client keys")
		}
		record.PinSubscription = pin.String
		record.RevokedAt = revoked.String
		records = append(records, record)
	}
	if err := rows.Err(); err != nil {
		return nil, errors.New("list client keys")
	}
	return records, nil
}

func (s *Service) Revoke(ctx context.Context, id string) error {
	if strings.TrimSpace(id) == "" {
		return errors.New("key id is required")
	}
	result, err := s.database.ExecContext(ctx, `
UPDATE api_keys SET revoked_at = ? WHERE id = ? AND revoked_at IS NULL`,
		time.Now().UTC().Format(time.RFC3339Nano), id)
	if err != nil {
		return errors.New("revoke client key")
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return errors.New("revoke client key")
	}
	if changed != 1 {
		return errors.New("client key not found or already revoked")
	}
	return nil
}

func (s *Service) Lookup(ctx context.Context, plaintext string) (*Record, error) {
	if !validPlaintext(plaintext) {
		return nil, nil
	}
	digest := sha256.Sum256([]byte(plaintext))
	var record Record
	var pin sql.NullString
	err := s.database.QueryRowContext(ctx, `
SELECT id, prefix, user, device, application, label, pin_subscription, created_at
FROM api_keys WHERE hash = ? AND revoked_at IS NULL`, digest[:]).Scan(
		&record.ID, &record.Prefix, &record.User, &record.Device, &record.Application,
		&record.Label, &pin, &record.CreatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, errors.New("lookup client key")
	}
	record.PinSubscription = pin.String
	return &record, nil
}

func validPlaintext(value string) bool {
	if len(value) != 36 || !strings.HasPrefix(value, "cdx_") {
		return false
	}
	decoded, err := base64.RawURLEncoding.DecodeString(value[4:])
	if err != nil || len(decoded) != 24 {
		zero(decoded)
		return false
	}
	zero(decoded)
	return true
}

func invalidIdentity(value string) bool {
	return value == "" || len(value) > 256 || containsControl(value)
}

func containsControl(value string) bool {
	for _, character := range value {
		if unicode.IsControl(character) {
			return true
		}
	}
	return false
}

func secureRandom(size int) ([]byte, error) {
	value := make([]byte, size)
	if _, err := io.ReadFull(rand.Reader, value); err != nil {
		zero(value)
		return nil, fmt.Errorf("generate client key: %w", err)
	}
	return value, nil
}

func zero(value []byte) {
	for i := range value {
		value[i] = 0
	}
}

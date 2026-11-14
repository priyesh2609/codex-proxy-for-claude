package translate

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"io"
	"os"
	"path/filepath"
)

const SignatureKeyFileName = "signature.key"

var errSignatureKeyConflict = errors.New("signature key conflict")

type SignatureKeyResult struct {
	Key     []byte
	Warning string
}

func (SignatureKeyResult) String() string   { return "[REDACTED_SIGNATURE_KEY]" }
func (SignatureKeyResult) GoString() string { return "[REDACTED_SIGNATURE_KEY]" }
func (SignatureKeyResult) MarshalJSON() ([]byte, error) {
	return []byte(`"[REDACTED_SIGNATURE_KEY]"`), nil
}

func LoadSignatureKey(dataDir, encodedEnvironmentKey string) SignatureKeyResult {
	if err := validateKeyDirectory(dataDir); err != nil {
		return SignatureKeyResult{Warning: "thinking continuity key unavailable"}
	}
	var desired []byte
	environmentProvided := encodedEnvironmentKey != ""
	if encodedEnvironmentKey != "" {
		decoded, err := base64.StdEncoding.DecodeString(encodedEnvironmentKey)
		if err != nil || len(decoded) < 32 {
			zero(decoded)
			return SignatureKeyResult{Warning: "thinking continuity key unavailable"}
		}
		desired = decoded
	}
	path := filepath.Join(dataDir, SignatureKeyFileName)
	existing, err := readSignatureKey(path)
	if err == nil {
		if len(desired) != 0 && !bytes.Equal(existing, desired) {
			zero(existing)
			zero(desired)
			return SignatureKeyResult{Warning: "thinking continuity key conflicts with existing key"}
		}
		zero(desired)
		return SignatureKeyResult{Key: existing}
	}
	if !errors.Is(err, os.ErrNotExist) {
		zero(desired)
		return SignatureKeyResult{Warning: "thinking continuity key unavailable"}
	}
	if len(desired) == 0 {
		desired = make([]byte, 32)
		if _, err := io.ReadFull(rand.Reader, desired); err != nil {
			zero(desired)
			return SignatureKeyResult{Warning: "thinking continuity key unavailable"}
		}
	}
	installed, err := installSignatureKey(dataDir, path, desired, environmentProvided)
	zero(desired)
	if err != nil {
		if errors.Is(err, errSignatureKeyConflict) {
			return SignatureKeyResult{Warning: "thinking continuity key conflicts with existing key"}
		}
		return SignatureKeyResult{Warning: "thinking continuity key unavailable"}
	}
	return SignatureKeyResult{Key: installed}
}

func validateKeyDirectory(dataDir string) error {
	info, err := os.Lstat(dataDir)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 || info.Mode().Perm() != 0o700 {
		return errors.New("invalid signature key directory")
	}
	return nil
}

func readSignatureKey(path string) ([]byte, error) {
	before, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !before.Mode().IsRegular() || before.Mode()&os.ModeSymlink != 0 || before.Mode().Perm() != 0o600 {
		return nil, errors.New("invalid signature key file")
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, errors.New("open signature key")
	}
	defer file.Close()
	opened, err := file.Stat()
	if err != nil || !opened.Mode().IsRegular() || opened.Mode().Perm() != 0o600 || !os.SameFile(before, opened) {
		return nil, errors.New("signature key changed while opening")
	}
	key, err := io.ReadAll(io.LimitReader(file, MaxEncryptedBlobBytes+1))
	if err != nil {
		zero(key)
		return nil, errors.New("read signature key")
	}
	after, err := os.Lstat(path)
	if err != nil || !after.Mode().IsRegular() || after.Mode().Perm() != 0o600 || !os.SameFile(opened, after) || len(key) < 32 || len(key) > MaxEncryptedBlobBytes {
		zero(key)
		return nil, errors.New("invalid signature key")
	}
	return key, nil
}

func installSignatureKey(dataDir, path string, key []byte, requireMatch bool) ([]byte, error) {
	temporary, err := os.CreateTemp(dataDir, ".signature-key-*")
	if err != nil {
		return nil, err
	}
	temporaryPath := temporary.Name()
	defer os.Remove(temporaryPath)
	fail := func(err error) ([]byte, error) {
		_ = temporary.Close()
		return nil, err
	}
	if err := temporary.Chmod(0o600); err != nil {
		return fail(err)
	}
	if _, err := temporary.Write(key); err != nil {
		return fail(err)
	}
	if err := temporary.Sync(); err != nil {
		return fail(err)
	}
	if err := temporary.Close(); err != nil {
		return nil, err
	}
	if err := os.Link(temporaryPath, path); err != nil {
		if errors.Is(err, os.ErrExist) {
			existing, readErr := readSignatureKey(path)
			if readErr == nil {
				if !requireMatch || bytes.Equal(existing, key) {
					return existing, nil
				}
				zero(existing)
				return nil, errSignatureKeyConflict
			}
			zero(existing)
		}
		return nil, err
	}
	directory, err := os.Open(dataDir)
	if err != nil {
		return nil, err
	}
	syncErr := directory.Sync()
	_ = directory.Close()
	if syncErr != nil {
		return nil, syncErr
	}
	return readSignatureKey(path)
}

// Fixed, value-free errors of the strict multi-provider key loader.
var (
	ErrSignatureKeyUnavailable = errors.New("signature_key_unavailable")
	ErrSignatureKeyMalformed   = errors.New("signature_key_malformed")
	ErrSignatureKeyConflict    = errors.New("signature_key_conflict")
)

// GatewaySignatureKeyBytes is the exact persistent signature-key length the
// multi-provider gateway accepts.
const GatewaySignatureKeyBytes = 32

// LoadGatewaySignatureKey is the strict multi-provider startup loader. It
// requires exactly one persistent regular 0600 signature.key of at least 32
// bytes inside the 0700 data directory (spec section 10.3 uses every byte of
// the existing key, and the README documents at least 32 decoded bytes, so a
// v1 64-byte key keeps working), atomically creating a 32-byte key (from
// SIGNATURE_KEY when set, which must decode to at least 32 bytes, otherwise
// from crypto/rand) for a new data directory. A malformed, wrongly-moded,
// symlinked, or too-short key, or an environment key that differs from the
// persisted one, fails with an error; unlike LoadSignatureKey (the explicit
// pinned-only compatibility loader) it never warns and continues without a
// key, so the gateway can never emit unmarked Codex thinking.
func LoadGatewaySignatureKey(dataDir, encodedEnvironmentKey string) (SignatureKeyResult, error) {
	if err := validateKeyDirectory(dataDir); err != nil {
		return SignatureKeyResult{}, ErrSignatureKeyUnavailable
	}
	var desired []byte
	defer func() { zero(desired) }()
	environmentProvided := encodedEnvironmentKey != ""
	if environmentProvided {
		decoded, err := base64.StdEncoding.Strict().DecodeString(encodedEnvironmentKey)
		if err != nil || len(decoded) < GatewaySignatureKeyBytes || len(decoded) > MaxEncryptedBlobBytes {
			zero(decoded)
			return SignatureKeyResult{}, ErrSignatureKeyMalformed
		}
		desired = decoded
	}
	path := filepath.Join(dataDir, SignatureKeyFileName)
	existing, err := readSignatureKey(path)
	switch {
	case err == nil:
		if environmentProvided && !bytes.Equal(existing, desired) {
			zero(existing)
			return SignatureKeyResult{}, ErrSignatureKeyConflict
		}
		return SignatureKeyResult{Key: existing}, nil
	case !errors.Is(err, os.ErrNotExist):
		return SignatureKeyResult{}, ErrSignatureKeyMalformed
	}
	if !environmentProvided {
		desired = make([]byte, GatewaySignatureKeyBytes)
		if _, err := io.ReadFull(rand.Reader, desired); err != nil {
			return SignatureKeyResult{}, ErrSignatureKeyUnavailable
		}
	}
	installed, err := installSignatureKey(dataDir, path, desired, environmentProvided)
	switch {
	case errors.Is(err, errSignatureKeyConflict):
		return SignatureKeyResult{}, ErrSignatureKeyConflict
	case err != nil:
		return SignatureKeyResult{}, ErrSignatureKeyUnavailable
	case len(installed) < GatewaySignatureKeyBytes: // a racing creator's key
		zero(installed)
		return SignatureKeyResult{}, ErrSignatureKeyMalformed
	}
	return SignatureKeyResult{Key: installed}, nil
}

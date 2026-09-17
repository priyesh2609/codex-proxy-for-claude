package acceptance

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const acceptanceLedgerDirectory = "acceptance-ledger"

type Scenario string

const (
	ScenarioEnterprisePinned      Scenario = "enterprise-pinned"
	ScenarioEnterprisePinnedRetry Scenario = "enterprise-pinned-retry"
	ScenarioOverflow              Scenario = "overflow"
)

type ArmedConfig struct {
	DataDir    string
	ArmPath    string
	Scenario   Scenario
	Runtime    RuntimeState
	RunWithKey func(string) error

	keyLifecycle func(context.Context, string, func(string) error) error
}

type armDocument struct {
	Version   int
	Scenario  Scenario
	StartupID string
	Nonce     string
}

type ledgerDocument struct {
	Version     int      `json:"version"`
	Scenario    Scenario `json:"scenario"`
	StartupID   string   `json:"startup_id"`
	NonceSHA256 string   `json:"nonce_sha256"`
	ConsumedAt  string   `json:"consumed_at"`
}

func RunArmed(ctx context.Context, config ArmedConfig) error {
	if ctx == nil || config.RunWithKey == nil {
		return armingError(config.Scenario)
	}
	if err := ConsumeArm(config.DataDir, config.ArmPath, config.Scenario, config.Runtime); err != nil {
		return err
	}
	lifecycle := config.keyLifecycle
	if lifecycle == nil {
		lifecycle = func(ctx context.Context, dataDir string, run func(string) error) error {
			return withEphemeralClientKey(ctx, dataDir, run)
		}
	}
	if err := lifecycle(ctx, config.DataDir, config.RunWithKey); err != nil {
		var acceptanceError *AcceptanceError
		if errors.As(err, &acceptanceError) {
			return acceptanceError
		}
		return &AcceptanceError{code: ErrorEphemeralKey, scenario: "key-lifecycle"}
	}
	return nil
}

// ConsumeArm validates and irreversibly records authorization for one live
// scenario before any client key is issued or inference request is sent.
func ConsumeArm(dataDir, armPath string, scenario Scenario, runtime RuntimeState) error {
	if !validScenario(scenario) || strings.TrimSpace(dataDir) == "" || strings.TrimSpace(armPath) == "" ||
		!validStartupID(runtime.StartupID) || (scenario == ScenarioOverflow && (runtime.ProRPMLimit != 1 || runtime.ProRPMUsed != 0)) {
		return armingError(scenario)
	}
	if err := validatePrivateDataDirectory(dataDir); err != nil {
		return armingError(scenario)
	}
	ledgerDir := filepath.Join(dataDir, acceptanceLedgerDirectory)
	if pathWithinDirectory(armPath, ledgerDir) {
		return armingError(scenario)
	}
	if err := ensurePrivateLedgerDirectory(ledgerDir); err != nil {
		return armingError(scenario)
	}
	ledgerPath := filepath.Join(ledgerDir, string(scenario)+".json")
	if _, err := os.Lstat(ledgerPath); err == nil {
		return &AcceptanceError{code: ErrorAlreadyRun, scenario: string(scenario)}
	} else if !errors.Is(err, os.ErrNotExist) {
		return armingError(scenario)
	}
	if scenario == ScenarioEnterprisePinnedRetry {
		originalPath := filepath.Join(ledgerDir, string(ScenarioEnterprisePinned)+".json")
		original, err := readLedgerDocument(originalPath)
		if err != nil || original.Version != 1 || original.Scenario != ScenarioEnterprisePinned ||
			!validStartupID(original.StartupID) || !validLedgerHash(original.NonceSHA256) || !validLedgerTime(original.ConsumedAt) {
			return armingError(scenario)
		}
	}
	document, armInfo, err := readArmDocument(armPath)
	if err != nil || document.Version != 1 || document.Scenario != scenario || document.StartupID != runtime.StartupID {
		return armingError(scenario)
	}
	nonce, err := hex.DecodeString(document.Nonce)
	validNonce := err == nil && len(nonce) == 32 && document.Nonce == strings.ToLower(document.Nonce)
	if !validNonce {
		clear(nonce)
		return armingError(scenario)
	}
	nonceHash := sha256.Sum256(nonce)
	clear(nonce)
	ledger := ledgerDocument{
		Version: 1, Scenario: scenario, StartupID: runtime.StartupID,
		NonceSHA256: hex.EncodeToString(nonceHash[:]), ConsumedAt: time.Now().UTC().Format(time.RFC3339Nano),
	}
	if err := createLedger(ledgerDir, ledgerPath, ledger); err != nil {
		if errors.Is(err, os.ErrExist) {
			return &AcceptanceError{code: ErrorAlreadyRun, scenario: string(scenario)}
		}
		return armingError(scenario)
	}
	currentArmInfo, err := os.Lstat(armPath)
	if err != nil || !os.SameFile(armInfo, currentArmInfo) {
		return armingError(scenario)
	}
	if err := os.Remove(armPath); err != nil {
		return armingError(scenario)
	}
	return nil
}

func validScenario(scenario Scenario) bool {
	return scenario == ScenarioEnterprisePinned || scenario == ScenarioEnterprisePinnedRetry || scenario == ScenarioOverflow
}

func validatePrivateDataDirectory(path string) error {
	info, err := os.Lstat(path)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 || info.Mode().Perm() != 0o700 {
		return errors.New("invalid data directory")
	}
	return nil
}

func pathWithinDirectory(path, directory string) bool {
	absolutePath, pathErr := filepath.Abs(path)
	absoluteDirectory, directoryErr := filepath.Abs(directory)
	if pathErr != nil || directoryErr != nil {
		return true
	}
	relative, err := filepath.Rel(absoluteDirectory, absolutePath)
	return err != nil || relative == "." || (relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator)))
}

func ensurePrivateLedgerDirectory(path string) error {
	if err := os.Mkdir(path, 0o700); err != nil {
		if !errors.Is(err, os.ErrExist) {
			return err
		}
	} else if err := os.Chmod(path, 0o700); err != nil {
		return err
	}
	info, err := os.Lstat(path)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 || info.Mode().Perm() != 0o700 {
		return errors.New("invalid ledger directory")
	}
	return nil
}

func readArmDocument(path string) (armDocument, os.FileInfo, error) {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 || info.Mode().Perm() != 0o600 || info.Size() <= 0 || info.Size() > 4096 {
		return armDocument{}, nil, errors.New("invalid arm file")
	}
	file, err := os.Open(path)
	if err != nil {
		return armDocument{}, nil, errors.New("invalid arm file")
	}
	defer file.Close()
	openedInfo, err := file.Stat()
	if err != nil || !os.SameFile(info, openedInfo) || !openedInfo.Mode().IsRegular() || openedInfo.Mode().Perm() != 0o600 || openedInfo.Size() <= 0 || openedInfo.Size() > 4096 {
		return armDocument{}, nil, errors.New("invalid arm file")
	}
	body, err := io.ReadAll(io.LimitReader(file, 4097))
	if err != nil || len(body) > 4096 {
		return armDocument{}, nil, errors.New("invalid arm file")
	}
	defer clear(body)
	document, err := decodeArmDocument(body)
	return document, openedInfo, err
}

func decodeArmDocument(body []byte) (armDocument, error) {
	decoder := json.NewDecoder(bytes.NewReader(body))
	token, err := decoder.Token()
	if err != nil || token != json.Delim('{') {
		return armDocument{}, errors.New("invalid arm document")
	}
	seen := make(map[string]bool, 4)
	var document armDocument
	for decoder.More() {
		keyToken, err := decoder.Token()
		key, ok := keyToken.(string)
		if err != nil || !ok || seen[key] {
			return armDocument{}, errors.New("invalid arm document")
		}
		seen[key] = true
		switch key {
		case "version":
			err = decoder.Decode(&document.Version)
		case "scenario":
			err = decoder.Decode(&document.Scenario)
		case "startup_id":
			err = decoder.Decode(&document.StartupID)
		case "nonce":
			err = decoder.Decode(&document.Nonce)
		default:
			return armDocument{}, errors.New("invalid arm document")
		}
		if err != nil {
			return armDocument{}, errors.New("invalid arm document")
		}
	}
	if token, err = decoder.Token(); err != nil || token != json.Delim('}') || len(seen) != 4 {
		return armDocument{}, errors.New("invalid arm document")
	}
	if _, err = decoder.Token(); err != io.EOF {
		return armDocument{}, errors.New("invalid arm document")
	}
	return document, nil
}

func readLedgerDocument(path string) (ledgerDocument, error) {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 || info.Mode().Perm() != 0o600 || info.Size() <= 0 || info.Size() > 4096 {
		return ledgerDocument{}, errors.New("invalid ledger file")
	}
	file, err := os.Open(path)
	if err != nil {
		return ledgerDocument{}, errors.New("invalid ledger file")
	}
	defer file.Close()
	opened, err := file.Stat()
	if err != nil || !os.SameFile(info, opened) || !opened.Mode().IsRegular() || opened.Mode().Perm() != 0o600 {
		return ledgerDocument{}, errors.New("invalid ledger file")
	}
	body, err := io.ReadAll(io.LimitReader(file, 4097))
	if err != nil || len(body) > 4096 {
		return ledgerDocument{}, errors.New("invalid ledger file")
	}
	defer clear(body)
	return decodeLedgerDocument(body)
}

func decodeLedgerDocument(body []byte) (ledgerDocument, error) {
	decoder := json.NewDecoder(bytes.NewReader(body))
	token, err := decoder.Token()
	if err != nil || token != json.Delim('{') {
		return ledgerDocument{}, errors.New("invalid ledger document")
	}
	seen := make(map[string]bool, 5)
	var document ledgerDocument
	for decoder.More() {
		keyToken, err := decoder.Token()
		key, ok := keyToken.(string)
		if err != nil || !ok || seen[key] {
			return ledgerDocument{}, errors.New("invalid ledger document")
		}
		seen[key] = true
		switch key {
		case "version":
			err = decoder.Decode(&document.Version)
		case "scenario":
			err = decoder.Decode(&document.Scenario)
		case "startup_id":
			err = decoder.Decode(&document.StartupID)
		case "nonce_sha256":
			err = decoder.Decode(&document.NonceSHA256)
		case "consumed_at":
			err = decoder.Decode(&document.ConsumedAt)
		default:
			return ledgerDocument{}, errors.New("invalid ledger document")
		}
		if err != nil {
			return ledgerDocument{}, errors.New("invalid ledger document")
		}
	}
	if token, err = decoder.Token(); err != nil || token != json.Delim('}') || len(seen) != 5 {
		return ledgerDocument{}, errors.New("invalid ledger document")
	}
	if _, err = decoder.Token(); err != io.EOF {
		return ledgerDocument{}, errors.New("invalid ledger document")
	}
	return document, nil
}

func validLedgerHash(value string) bool {
	decoded, err := hex.DecodeString(value)
	valid := err == nil && len(decoded) == sha256.Size && value == strings.ToLower(value)
	clear(decoded)
	return valid
}

func validLedgerTime(value string) bool {
	_, err := time.Parse(time.RFC3339Nano, value)
	return err == nil
}

func createLedger(directory, path string, document ledgerDocument) error {
	body, err := json.Marshal(document)
	if err != nil {
		return err
	}
	body = append(body, '\n')
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if err := file.Chmod(0o600); err != nil {
		_ = file.Close()
		return err
	}
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 {
		_ = file.Close()
		return errors.New("invalid ledger file")
	}
	writeErr := func() error {
		if _, err := file.Write(body); err != nil {
			return err
		}
		if err := file.Sync(); err != nil {
			return err
		}
		return file.Close()
	}()
	clear(body)
	if writeErr != nil {
		_ = file.Close()
		return writeErr
	}
	directoryHandle, err := os.Open(directory)
	if err != nil {
		return err
	}
	syncErr := directoryHandle.Sync()
	closeErr := directoryHandle.Close()
	if syncErr != nil {
		return syncErr
	}
	return closeErr
}

func armingError(scenario Scenario) error {
	name := string(scenario)
	if !validScenario(scenario) {
		name = "arming"
	}
	return &AcceptanceError{code: ErrorArming, scenario: name}
}

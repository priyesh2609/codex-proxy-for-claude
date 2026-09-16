package credentials

import (
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

const KeyFileName = "credentials.key"

func loadOrCreateKey(dataDir string, encryptedRowsExist bool) ([]byte, error) {
	if err := validateDataDirectory(dataDir); err != nil {
		return nil, err
	}
	path := filepath.Join(dataDir, KeyFileName)
	key, err := readKey(path)
	if err == nil {
		return key, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if encryptedRowsExist {
		return nil, errors.New("credential key is missing for encrypted rows")
	}
	return createKey(dataDir, path)
}

func validateDataDirectory(dataDir string) error {
	info, err := os.Lstat(dataDir)
	if err != nil {
		return errors.New("credential data directory is unavailable")
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return errors.New("credential data directory must be a directory")
	}
	if info.Mode().Perm() != 0o700 {
		return errors.New("credential data directory permissions must be 0700")
	}
	return nil
}

func readKey(path string) ([]byte, error) {
	before, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !before.Mode().IsRegular() || before.Mode()&os.ModeSymlink != 0 {
		return nil, errors.New("credential key must be a regular file")
	}
	if before.Mode().Perm() != 0o600 {
		return nil, errors.New("credential key permissions must be 0600")
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, errors.New("open credential key")
	}
	defer file.Close()
	opened, err := file.Stat()
	if err != nil || !opened.Mode().IsRegular() || opened.Mode().Perm() != 0o600 || !os.SameFile(before, opened) {
		return nil, errors.New("credential key changed while opening")
	}
	key, err := io.ReadAll(io.LimitReader(file, 33))
	if err != nil {
		zero(key)
		return nil, errors.New("read credential key")
	}
	after, err := os.Lstat(path)
	if err != nil || !after.Mode().IsRegular() || after.Mode().Perm() != 0o600 || !os.SameFile(opened, after) {
		zero(key)
		return nil, errors.New("credential key changed while reading")
	}
	if len(key) != 32 {
		zero(key)
		return nil, errors.New("credential key must contain exactly 32 bytes")
	}
	return key, nil
}

func createKey(dataDir, path string) ([]byte, error) {
	key := make([]byte, 32)
	if _, err := io.ReadFull(rand.Reader, key); err != nil {
		zero(key)
		return nil, errors.New("generate credential key")
	}
	temporary, err := os.CreateTemp(dataDir, ".credentials-key-*")
	if err != nil {
		zero(key)
		return nil, errors.New("create temporary credential key")
	}
	temporaryPath := temporary.Name()
	defer os.Remove(temporaryPath)
	failed := func() ([]byte, error) {
		_ = temporary.Close()
		zero(key)
		return nil, errors.New("persist credential key")
	}
	if err := temporary.Chmod(0o600); err != nil {
		return failed()
	}
	if _, err := temporary.Write(key); err != nil {
		return failed()
	}
	if err := temporary.Sync(); err != nil {
		return failed()
	}
	if err := temporary.Close(); err != nil {
		zero(key)
		return nil, errors.New("persist credential key")
	}
	if err := os.Link(temporaryPath, path); err != nil {
		zero(key)
		if errors.Is(err, os.ErrExist) {
			return readKey(path)
		}
		return nil, fmt.Errorf("install credential key: %w", err)
	}
	directory, err := os.Open(dataDir)
	if err != nil {
		zero(key)
		return nil, errors.New("sync credential key directory")
	}
	err = directory.Sync()
	_ = directory.Close()
	if err != nil {
		zero(key)
		return nil, errors.New("sync credential key directory")
	}
	installed, err := readKey(path)
	zero(key)
	return installed, err
}

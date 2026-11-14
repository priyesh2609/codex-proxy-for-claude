package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"

	"modernc.org/sqlite"
)

func init() {
	// Short-lived CLI processes must not unlink and recreate WAL sidecars while
	// the server still has the previous WAL index mapped. Keeping the sidecars
	// stable lets long-lived connections observe later cross-process commits.
	sqlite.RegisterConnectionHook(func(connection sqlite.ExecQuerierContext, _ string) error {
		fileControl, ok := connection.(sqlite.FileControl)
		if !ok {
			return errors.New("sqlite connection does not support persistent WAL")
		}
		mode, err := fileControl.FileControlPersistWAL("main", 1)
		if err != nil {
			return fmt.Errorf("enable persistent WAL: %w", err)
		}
		if mode != 1 {
			return errors.New("enable persistent WAL")
		}
		return nil
	})
}

type Store struct {
	*sql.DB
}

func Open(dataDir string) (*Store, error) {
	absoluteDataDir, err := filepath.Abs(dataDir)
	if err != nil {
		return nil, errors.New("resolve data directory")
	}
	if err := secureDataDirectory(absoluteDataDir); err != nil {
		return nil, err
	}
	databasePath := filepath.Join(absoluteDataDir, "codex-proxy.db")
	databaseFile, err := secureDatabaseFile(databasePath)
	if err != nil {
		return nil, err
	}
	defer databaseFile.Close()
	for _, suffix := range []string{"-wal", "-shm"} {
		if err := secureExistingSQLiteFile(databasePath + suffix); err != nil {
			return nil, err
		}
	}
	// The read-only diagnostic pass runs before any write-capable connection
	// exists, so a rejection leaves the database and WAL bytes unchanged.
	if err := preflightMigration12ReadOnly(context.Background(), databasePath); err != nil {
		return nil, err
	}
	dsn := (&url.URL{
		Scheme:   "file",
		Path:     databasePath,
		RawQuery: "_pragma=journal_mode%28WAL%29&_pragma=busy_timeout%285000%29&_pragma=foreign_keys%281%29&_pragma=synchronous%28NORMAL%29",
	}).String()
	database, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}
	database.SetMaxOpenConns(8)
	if err := (&Store{DB: database}).migrate(context.Background()); err != nil {
		_ = database.Close()
		return nil, err
	}
	// close(2) on ANY descriptor for a file drops every POSIX lock this process
	// holds on it, including SQLite's SHARED lock on the database and its DMS
	// lock on -shm. Close the migration pool before the descriptor checks and
	// open the returned pool only after the last descriptor is closed.
	if err := database.Close(); err != nil {
		return nil, fmt.Errorf("close migration pool: %w", err)
	}
	if err := verifyDatabaseFile(databasePath, databaseFile); err != nil {
		return nil, err
	}
	for _, suffix := range []string{"-wal", "-shm"} {
		if err := secureExistingSQLiteFile(databasePath + suffix); err != nil {
			return nil, err
		}
	}
	if err := databaseFile.Close(); err != nil {
		return nil, errors.New("close database file")
	}
	database, err = sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}
	database.SetMaxOpenConns(8)
	return &Store{DB: database}, nil
}

func secureDataDirectory(path string) error {
	before, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		if err := os.MkdirAll(path, 0o700); err != nil {
			return errors.New("create data directory")
		}
		before, err = os.Lstat(path)
	}
	if err != nil {
		return errors.New("inspect data directory")
	}
	if !before.IsDir() || before.Mode()&os.ModeSymlink != 0 {
		return errors.New("data directory must be an ordinary directory")
	}
	directory, err := os.Open(path)
	if err != nil {
		return errors.New("open data directory")
	}
	defer directory.Close()
	opened, err := directory.Stat()
	if err != nil || !opened.IsDir() || !os.SameFile(before, opened) {
		return errors.New("data directory changed while opening")
	}
	if err := directory.Chmod(0o700); err != nil {
		return errors.New("secure data directory")
	}
	after, err := os.Lstat(path)
	if err != nil || !after.IsDir() || after.Mode()&os.ModeSymlink != 0 || after.Mode().Perm() != 0o700 || !os.SameFile(opened, after) {
		return errors.New("data directory changed while securing")
	}
	return nil
}

func secureDatabaseFile(path string) (*os.File, error) {
	for attempt := 0; attempt < 2; attempt++ {
		before, err := os.Lstat(path)
		if errors.Is(err, os.ErrNotExist) {
			file, createErr := os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
			if errors.Is(createErr, os.ErrExist) {
				continue
			}
			if createErr != nil {
				return nil, errors.New("create database file")
			}
			if err := secureOpenedDatabaseFile(path, nil, file); err != nil {
				_ = file.Close()
				return nil, err
			}
			return file, nil
		}
		if err != nil {
			return nil, errors.New("inspect database file")
		}
		if !before.Mode().IsRegular() || before.Mode()&os.ModeSymlink != 0 {
			return nil, errors.New("database file must be a regular file")
		}
		file, err := os.Open(path)
		if err != nil {
			return nil, errors.New("open database file")
		}
		if err := secureOpenedDatabaseFile(path, before, file); err != nil {
			_ = file.Close()
			return nil, err
		}
		return file, nil
	}
	return nil, errors.New("database file changed while creating")
}

func secureOpenedDatabaseFile(path string, before os.FileInfo, file *os.File) error {
	opened, err := file.Stat()
	if err != nil || !opened.Mode().IsRegular() {
		return errors.New("database file must be a regular file")
	}
	if before != nil && !os.SameFile(before, opened) {
		return errors.New("database file changed while opening")
	}
	if err := file.Chmod(0o600); err != nil {
		return errors.New("secure database file")
	}
	return verifyDatabaseFile(path, file)
}

func verifyDatabaseFile(path string, file *os.File) error {
	opened, err := file.Stat()
	if err != nil || !opened.Mode().IsRegular() || opened.Mode().Perm() != 0o600 {
		return errors.New("database file changed while open")
	}
	after, err := os.Lstat(path)
	if err != nil || !after.Mode().IsRegular() || after.Mode()&os.ModeSymlink != 0 || after.Mode().Perm() != 0o600 || !os.SameFile(opened, after) {
		return errors.New("database file changed while open")
	}
	return nil
}

func secureExistingSQLiteFile(path string) error {
	before, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return errors.New("inspect SQLite sidecar")
	}
	if !before.Mode().IsRegular() || before.Mode()&os.ModeSymlink != 0 {
		return errors.New("SQLite sidecar must be a regular file")
	}
	file, err := os.Open(path)
	if err != nil {
		return errors.New("open SQLite sidecar")
	}
	defer file.Close()
	opened, err := file.Stat()
	if err != nil || !opened.Mode().IsRegular() || !os.SameFile(before, opened) {
		return errors.New("SQLite sidecar changed while opening")
	}
	if err := file.Chmod(0o600); err != nil {
		return errors.New("secure SQLite sidecar")
	}
	after, err := os.Lstat(path)
	if err != nil || !after.Mode().IsRegular() || after.Mode()&os.ModeSymlink != 0 || after.Mode().Perm() != 0o600 || !os.SameFile(opened, after) {
		return errors.New("SQLite sidecar changed while securing")
	}
	return nil
}

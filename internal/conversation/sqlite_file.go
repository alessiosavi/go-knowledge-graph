package conversation

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
)

// SQLitePath is shared by the database, sidecars and serving lock.
type SQLitePath struct{ path string }

func (p SQLitePath) String() string { return p.path }

func ResolveSQLitePath(path string, createDir bool) (SQLitePath, error) {
	if path == "" {
		return SQLitePath{}, errors.New("conversation database path is required")
	}
	absolute, err := filepath.Abs(path)
	if err != nil {
		return SQLitePath{}, err
	}
	// Abs cleans dot components before following directory symlinks, as
	// SQLite paths have historically been cleaned in this store.
	dir := filepath.Dir(absolute)
	if createDir {
		if err := os.MkdirAll(dir, 0700); err != nil {
			return SQLitePath{}, err
		}
	}
	dir, err = filepath.EvalSymlinks(dir)
	if err != nil {
		return SQLitePath{}, err
	}
	return SQLitePath{path: filepath.Join(dir, filepath.Base(absolute))}, nil
}

func sqliteFileInfo(path string) (os.FileInfo, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", path)
	}
	return info, nil
}

func prepareSQLiteFile(ctx context.Context, path string, existingOnly bool, migrations []fs.DirEntry) error {
	info, err := sqliteFileInfo(path)
	if err != nil && (existingOnly || !errors.Is(err, os.ErrNotExist)) {
		return err
	}
	if !existingOnly && (info == nil || info.Size() == 0) {
		for _, suffix := range []string{"-journal", "-wal", "-shm"} {
			exists, err := sqliteSidecarExists(path + suffix)
			if err != nil {
				return err
			}
			if exists {
				return fmt.Errorf("cannot initialize conversation database with existing sidecar %q", path+suffix)
			}
		}
		return initializeSQLiteFile(ctx, path, info, migrations)
	}
	wal, err := screenSQLiteFile(path, len(migrations))
	if err != nil || !wal {
		return err
	}
	// A rejected WAL database must remain uncheckpointed. SQLite can
	// checkpoint on closing the last writable connection even after reads.
	db, _, err := openSQLiteSource(ctx, path, len(migrations))
	if err != nil {
		return err
	}
	return db.Close()
}

func initializeSQLiteFile(ctx context.Context, path string, original os.FileInfo, migrations []fs.DirEntry) error {
	temp, err := os.CreateTemp(filepath.Dir(path), ".gkg-state-init-*")
	if err != nil {
		return err
	}
	for _, suffix := range []string{"", "-journal", "-wal", "-shm"} {
		defer os.Remove(temp.Name() + suffix)
	}
	if err := temp.Close(); err != nil {
		return err
	}
	db, err := openSQLiteWriter(temp.Name())
	if err != nil {
		return err
	}
	migrationErr := migrateSQLite(ctx, db, migrations, true)
	if err := errors.Join(migrationErr, db.Close()); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	// The serving lock protects initialization. Also reject an unexpected
	// change to the destination while the temporary store was being built.
	current, err := os.Lstat(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if current != nil && (original == nil || !os.SameFile(original, current) || current.Size() != 0) {
		return fmt.Errorf("%s: %w", path, fs.ErrExist)
	}
	return os.Rename(temp.Name(), path)
}

// screenSQLiteFile checks the main header when no journal can supersede it.
// The return value reports whether SQLite must validate against a WAL.
func screenSQLiteFile(path string, supported int) (bool, error) {
	wal, err := sqliteSidecarExists(path + "-wal")
	if err != nil || wal {
		return wal, err
	}
	rollback, err := sqliteSidecarExists(path + "-journal")
	if err != nil || rollback {
		return false, err
	}
	_, err = readSQLiteHeaderVersion(path, supported)
	return false, err
}

func sqliteSidecarExists(path string) (bool, error) {
	_, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

func readSQLiteHeaderVersion(path string, supported int) (int, error) {
	file, err := os.Open(path)
	if err != nil {
		return 0, err
	}
	defer file.Close()
	var header [100]byte
	if _, err := io.ReadFull(file, header[:]); err != nil {
		return 0, fmt.Errorf("read SQLite header: %w", err)
	}
	if string(header[:16]) != "SQLite format 3\x00" {
		return 0, errors.New("invalid SQLite file header")
	}
	application := int(int32(binary.BigEndian.Uint32(header[68:72])))
	version := int(int32(binary.BigEndian.Uint32(header[60:64])))
	return validateSQLiteVersion(application, version, supported)
}

package conversation

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// BackupSQLite publishes a complete VACUUM INTO export with mode 0600. A hard
// link in the destination directory makes publication atomic without
// replacing an existing path, including an empty file.
func BackupSQLite(ctx context.Context, source, out string) error {
	sourcePath, err := ResolveSQLitePath(source, false)
	if err != nil {
		return err
	}
	source = sourcePath.String()
	if _, err := sqliteFileInfo(source); err != nil {
		return fmt.Errorf("open conversation database for backup: %w", err)
	}
	files, err := sqliteMigrations.ReadDir("migrations")
	if err != nil {
		return err
	}
	if _, err := screenSQLiteFile(source, len(files)); err != nil {
		return err
	}
	db, version, err := openSQLiteSource(ctx, source, len(files))
	if err != nil {
		return err
	}
	defer db.Close()
	if version == 0 {
		return errors.New("conversation database schema is not initialized")
	}
	path, err := filepath.Abs(out)
	if err != nil {
		return err
	}
	if _, err := os.Lstat(path); err == nil {
		return fmt.Errorf("%s: %w", path, fs.ErrExist)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	temp, err := os.CreateTemp(filepath.Dir(path), ".gkg-state-backup-*")
	if err != nil {
		return err
	}
	defer os.Remove(temp.Name())
	defer temp.Close()
	// SQLite accepts an INTO target that does not exist or is an empty file
	// (https://sqlite.org/lang_vacuum.html#vacuuminto); CreateTemp reserves a
	// unique empty 0600 file in the destination directory, and VACUUM INTO
	// writes into that same inode, so temp.Sync below syncs the export.
	if _, err := db.ExecContext(ctx, "VACUUM INTO ?", temp.Name()); err != nil {
		return err
	}
	exportVersion, err := readSQLiteHeaderVersion(temp.Name(), len(files))
	if err != nil {
		return fmt.Errorf("validate conversation backup: %w", err)
	}
	if exportVersion == 0 {
		return errors.New("conversation backup schema is not initialized")
	}
	if err := temp.Sync(); err != nil {
		return err
	}
	return os.Link(temp.Name(), path)
}

// PurgeConversation re-applies a known deletion by conversation ID after
// a restore. The operator is authorized for every principal and domain.
func (s *SQLite) PurgeConversation(ctx context.Context, id string) (int64, error) {
	return s.purge(ctx, "c.id = ?", id, false)
}

// PurgeUser removes the user key across every principal and domain. Write
// matching per-principal fences in the same transaction as the deletion.
func (s *SQLite) PurgeUser(ctx context.Context, user string) (int64, error) {
	return s.purge(ctx, "c.user_key = ?", user, true)
}

func (s *SQLite) purge(ctx context.Context, predicate, value string, fenceUser bool) (int64, error) {
	if value == "" {
		return 0, ErrConflict
	}
	var count int64
	err := sqliteTransaction(ctx, s.writer, func(tx *sql.Tx) error {
		now := s.opts.Now()
		if fenceUser {
			if _, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO forget_fences
				SELECT DISTINCT caller_source, caller_name, user_key, 1, ?, ?
				FROM conversations c WHERE c.user_key = ?`, now.UnixNano(), now.Add(deletionRetention).UnixNano(), value); err != nil {
				return err
			}
		}
		var err error
		count, err = deleteSQLiteConversations(ctx, tx, now, predicate, value)
		return err
	})
	if err != nil {
		return 0, err
	}
	return count, nil
}

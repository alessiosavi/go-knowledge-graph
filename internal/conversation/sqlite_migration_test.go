package conversation

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestSQLiteOpenRecoversInterruptedMigration(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	live := filepath.Join(root, "uncommitted.db")
	db, err := sql.Open("sqlite", live)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	setup := fmt.Sprintf(`PRAGMA journal_mode=DELETE; PRAGMA application_id=%d;
		PRAGMA auto_vacuum=INCREMENTAL; VACUUM;
		PRAGMA cache_size=1; PRAGMA synchronous=FULL`, sqliteApplicationID)
	if _, err := db.ExecContext(ctx, setup); err != nil {
		t.Fatal(err)
	}
	script, err := sqliteMigrations.ReadFile("migrations/001_initial.sql")
	if err != nil {
		t.Fatal(err)
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, string(script)+"\nPRAGMA user_version=1;"); err != nil {
		t.Fatal(err)
	}
	// Copy the spilled database pages and hot journal before SQLite rolls
	// back the source transaction. The copy has no live connections.
	path := filepath.Join(root, "interrupted.db")
	for _, suffix := range []string{"", "-journal"} {
		data, err := os.ReadFile(live + suffix)
		if err != nil {
			t.Fatal(err)
		}
		if suffix == "-journal" && (len(data) < 512 || binary.BigEndian.Uint64(data[:8]) != 0xd9d505f920a163d7) {
			t.Fatal("fixture is missing a hot rollback journal")
		}
		if err := os.WriteFile(path+suffix, data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	store := openTestSQLite(t, path, SQLiteOptions{ExistingOnly: true})
	first := createSQLiteFixture(t, store, "recovered")
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store = openTestSQLite(t, path, SQLiteOptions{ExistingOnly: true})
	if _, err := store.Get(ctx, first.Access, first.ID); err != nil {
		t.Fatalf("reopen after recovery: %v", err)
	}
}

func TestSQLiteCanceledInitializationDoesNotPublish(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "agent.db")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if store, err := OpenSQLite(ctx, SQLiteOptions{Path: path}); !errors.Is(err, context.Canceled) {
		if store != nil {
			_ = store.Close()
		}
		t.Fatalf("canceled open = %v", err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 0 {
		t.Fatalf("canceled open left files: %v, %v", entries, err)
	}
	openTestSQLite(t, path, SQLiteOptions{})
}

func TestSQLiteRejectsClosedForeignWALWithoutSidecars(t *testing.T) {
	for _, action := range []string{"open", "backup"} {
		t.Run(action, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "foreign.db")
			db, err := sql.Open("sqlite", path)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			if _, err := db.ExecContext(t.Context(), "PRAGMA journal_mode=WAL; CREATE TABLE foreign_data (val TEXT); PRAGMA user_version=1"); err != nil {
				t.Fatal(err)
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			checkOnlySource := func() {
				t.Helper()
				entries, err := os.ReadDir(dir)
				if err != nil || len(entries) != 1 || entries[0].Name() != "foreign.db" {
					t.Errorf("expected only the source file, found %v, %v", entries, err)
				}
			}
			checkOnlySource()
			if action == "backup" {
				err = BackupSQLite(t.Context(), path, filepath.Join(dir, "backup.db"))
			} else {
				var store *SQLite
				store, err = OpenSQLite(t.Context(), SQLiteOptions{Path: path})
				if store != nil {
					_ = store.Close()
				}
			}
			if err == nil || !strings.Contains(err.Error(), "application ID") {
				t.Fatalf("%s error = %v", action, err)
			}
			checkOnlySource()
		})
	}
}

type backupInterleavingContext struct {
	context.Context
	beforeExport func()
}

func (c backupInterleavingContext) Done() <-chan struct{} {
	c.beforeExport()
	return c.Context.Done()
}

func TestSQLiteBackupRefusesUnsupportedExport(t *testing.T) {
	for _, tc := range []struct {
		name, update, diagnostic string
	}{
		{"newer", "PRAGMA user_version=2", "exceeds supported version"},
		{"foreign", "PRAGMA application_id=0", "application ID"},
		{"uninitialized", "PRAGMA user_version=0", "schema is not initialized"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "serving.db")
			db := openTestSQLite(t, path, SQLiteOptions{})
			dir := t.TempDir()
			dest := filepath.Join(dir, "backup.db")
			var once sync.Once
			var updated bool
			var hookErr error
			ctx := backupInterleavingContext{t.Context(), func() {
				// The export path exists only after source validation. Interleave
				// the update before SQLite executes VACUUM INTO.
				matches, err := filepath.Glob(filepath.Join(dir, ".gkg-state-backup-*"))
				if err == nil && len(matches) != 0 {
					once.Do(func() {
						_, hookErr = db.writer.ExecContext(t.Context(), tc.update)
						updated = true
					})
				}
			}}
			err := BackupSQLite(ctx, path, dest)
			if !updated || hookErr != nil {
				t.Fatalf("interleaved update reached = %t, update error = %v", updated, hookErr)
			}
			if err == nil || !strings.Contains(err.Error(), tc.diagnostic) {
				t.Errorf("backup error = %v, want %q", err, tc.diagnostic)
			}
			entries, err := os.ReadDir(dir)
			if err != nil || len(entries) != 0 {
				t.Errorf("rejected export left files: %v, %v", entries, err)
			}
		})
	}
}

func TestSQLiteOpenRejectsForeignAndNewerDatabasesBeforeWrites(t *testing.T) {
	for _, tc := range []struct {
		name, table          string
		application, version int
		diagnostic           string
	}{
		{name: "foreign", table: "external_record", version: 1, diagnostic: "application ID"},
		{name: "newer", table: "external_record", application: sqliteApplicationID, version: 2, diagnostic: "exceeds supported version"},
		{name: "rollback", table: "responses", application: sqliteApplicationID, version: 0, diagnostic: "already exists"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			path := filepath.Join(t.TempDir(), "state.db")
			db, err := sql.Open("sqlite", path)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			setup := fmt.Sprintf(`CREATE TABLE %s (data TEXT); INSERT INTO %s VALUES ('keep');
				PRAGMA application_id=%d; PRAGMA user_version=%d`, tc.table, tc.table, tc.application, tc.version)
			if _, err := db.ExecContext(ctx, setup); err != nil {
				t.Fatal(err)
			}
			before, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			opened, err := OpenSQLite(ctx, SQLiteOptions{Path: path, ExistingOnly: true})
			if opened != nil {
				_ = opened.Close()
			}
			if err == nil || !strings.Contains(err.Error(), tc.diagnostic) {
				t.Fatalf("open = %v, want %q", err, tc.diagnostic)
			}
			if tc.version == 0 {
				// Recognized v0 stores enter WAL before migration. A failing
				// migration must still roll back the schema, version and data.
				var version, tables int
				var kept string
				if err := db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil || version != 0 {
					t.Fatalf("failed migration left schema version %d: %v", version, err)
				}
				if err := db.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_schema WHERE name='conversations'").Scan(&tables); err != nil || tables != 0 {
					t.Fatalf("failed migration left %d conversations tables: %v", tables, err)
				}
				if err := db.QueryRowContext(ctx, "SELECT data FROM responses").Scan(&kept); err != nil || kept != "keep" {
					t.Fatalf("failed migration altered the original response: %q, %v", kept, err)
				}
				return
			}
			if after, err := os.ReadFile(path); err != nil || !bytes.Equal(before, after) {
				t.Fatalf("failed open changed the database: %v", err)
			}
			dest := filepath.Join(t.TempDir(), "backup.db")
			if err := BackupSQLite(ctx, path, dest); err == nil || !strings.Contains(err.Error(), tc.diagnostic) {
				t.Fatalf("backup = %v, want %q", err, tc.diagnostic)
			}
		})
	}
}

func TestSQLiteBackupPreservesSourceJournalMode(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "source.db")
	store := openTestSQLite(t, path, SQLiteOptions{})
	first := createSQLiteFixture(t, store, "first")
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	source, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer source.Close()
	if _, err := source.ExecContext(ctx, "PRAGMA journal_mode=DELETE"); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(t.TempDir(), "backup.db")
	if err := BackupSQLite(ctx, path, dest); err != nil {
		t.Fatal(err)
	}
	if after, err := os.ReadFile(path); err != nil || !bytes.Equal(before, after) {
		t.Fatalf("backup changed the source: %v", err)
	}
	backup := openTestSQLite(t, dest, SQLiteOptions{ExistingOnly: true})
	if _, err := backup.Get(ctx, first.Access, first.ID); err != nil {
		t.Fatalf("backup did not contain the source response: %v", err)
	}
}

func TestSQLiteOpenLeavesForeignWALUncheckpointed(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	live := filepath.Join(dir, "live.db")
	db, err := sql.Open("sqlite", live)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	setup := fmt.Sprintf(`PRAGMA application_id=%d; PRAGMA user_version=1; PRAGMA journal_mode=WAL;
		CREATE TABLE external_record (data TEXT); INSERT INTO external_record VALUES ('keep');
		PRAGMA application_id=0`, sqliteApplicationID)
	if _, err := db.ExecContext(ctx, setup); err != nil {
		t.Fatal(err)
	}
	// Copy a stable, uncheckpointed snapshot to a path with no other
	// connections. Closing a read/write opener there can checkpoint it.
	path := filepath.Join(dir, "foreign.db")
	before := make(map[string][]byte)
	for _, suffix := range []string{"", "-wal"} {
		data, err := os.ReadFile(live + suffix)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path+suffix, data, 0600); err != nil {
			t.Fatal(err)
		}
		before[suffix] = data
	}
	opened, err := OpenSQLite(ctx, SQLiteOptions{Path: path, ExistingOnly: true})
	if opened != nil {
		_ = opened.Close()
	}
	if err == nil || !strings.Contains(err.Error(), "application ID") {
		t.Fatalf("open = %v, want application ID rejection", err)
	}
	if err := BackupSQLite(ctx, path, filepath.Join(dir, "backup.db")); err == nil || !strings.Contains(err.Error(), "application ID") {
		t.Fatalf("backup = %v, want application ID rejection", err)
	}
	for suffix, data := range before {
		if after, err := os.ReadFile(path + suffix); err != nil || !bytes.Equal(data, after) {
			t.Errorf("refusing the foreign database changed %q: %v", suffix, err)
		}
	}
}

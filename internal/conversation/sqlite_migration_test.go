package conversation

import (
	"bytes"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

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
			if after, err := os.ReadFile(path); err != nil || !bytes.Equal(before, after) {
				t.Fatalf("failed open changed the database: %v", err)
			}
			if tc.version > 0 {
				dest := filepath.Join(t.TempDir(), "backup.db")
				if err := BackupSQLite(ctx, path, dest); err == nil || !strings.Contains(err.Error(), tc.diagnostic) {
					t.Fatalf("backup = %v, want %q", err, tc.diagnostic)
				}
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
	if _, err := db.ExecContext(ctx, `PRAGMA journal_mode=WAL;
		CREATE TABLE external_record (data TEXT); INSERT INTO external_record VALUES ('keep');
		PRAGMA user_version=1`); err != nil {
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
	for suffix, data := range before {
		if after, err := os.ReadFile(path + suffix); err != nil || !bytes.Equal(data, after) {
			t.Errorf("refusing the foreign database changed %q: %v", suffix, err)
		}
	}
}

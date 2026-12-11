package conversation

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func openTestSQLite(t *testing.T, path string, opts SQLiteOptions) *SQLite {
	t.Helper()
	opts.Path = path
	if opts.FreeBytes == nil {
		opts.FreeBytes = func(string) (int64, error) { return 1 << 40, nil }
	}
	store, err := OpenSQLite(t.Context(), opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

func sqliteFixture(id string) (Conversation, ResponseRecord) {
	conv := Conversation{ID: "conv-" + id, Access: Access{Principal: Principal{Source: "edge", Name: "customer"}, Domain: "shop"}, User: "visitor"}
	first := ResponseRecord{ID: id, ConversationID: conv.ID, Access: conv.Access, User: conv.User,
		Turn: Turn{Input: "shopper draft", Output: "result"}, Rendered: []byte(`{"output_text":"result"}`)}
	return conv, first
}

func createSQLiteFixture(t *testing.T, store *SQLite, id string) ResponseRecord {
	t.Helper()
	conv, first := sqliteFixture(id)
	if err := store.Create(t.Context(), conv, first); err != nil {
		t.Fatal(err)
	}
	return first
}

func TestSQLiteMigrationAndWALRestart(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "state ?#.db")
	store := openTestSQLite(t, path, SQLiteOptions{})
	for query, want := range map[string]string{
		"PRAGMA user_version": "1", "PRAGMA journal_mode": "wal", "PRAGMA auto_vacuum": "2",
		"PRAGMA wal_autocheckpoint": "1000", "PRAGMA foreign_keys": "1",
	} {
		var got string
		if err := store.writer.QueryRowContext(ctx, query).Scan(&got); err != nil || got != want {
			t.Fatalf("%s = %q, want %q (%v)", query, got, want, err)
		}
	}
	// Keep an independent read connection open across Close so that
	// SQLite cannot checkpoint as the last connection shuts down.
	reader := openTestSQLite(t, path, SQLiteOptions{})
	tx := pinSQLiteReader(t, reader)
	first := createSQLiteFixture(t, store, "first")
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	if size, err := stateFileSize(path + "-wal"); err != nil || size == 0 {
		t.Fatalf("expected uncheckpointed WAL after Close, size %d, err %v", size, err)
	}
	reopened := openTestSQLite(t, path, SQLiteOptions{})
	_ = tx.Rollback()
	if got, err := reopened.Get(ctx, first.Access, first.ID); err != nil || string(got.Rendered) != string(first.Rendered) {
		t.Fatalf("reopened response = %+v, err %v", got, err)
	}
}

func pinSQLiteReader(t *testing.T, store *SQLite) *sql.Tx {
	t.Helper()
	tx, err := store.readers.BeginTx(t.Context(), &sql.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Rollback() })
	var count int
	if err := tx.QueryRowContext(t.Context(), "SELECT count(*) FROM conversations").Scan(&count); err != nil {
		t.Fatal(err)
	}
	return tx
}

func TestSQLitePinnedReaderAndLRUEviction(t *testing.T) {
	ctx := t.Context()
	now := time.Now()
	store := openTestSQLite(t, filepath.Join(t.TempDir(), "state.db"), SQLiteOptions{Now: func() time.Time { return now }})
	older, cold := sqliteFixture("older")
	cold.Rendered = []byte(`"` + strings.Repeat("x", 160<<10) + `"`)
	if err := store.Create(ctx, older, cold); err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Second)
	recent := createSQLiteFixture(t, store, "recent")
	now = now.Add(time.Second)
	if err := store.Touch(ctx, cold.Access, cold.ID); err != nil {
		t.Fatal(err)
	}
	// recent is now the coldest. Give it a large continuation so one
	// eviction can reclaim enough space while older remains available.
	tx := pinSQLiteReader(t, store)
	continued := recent
	continued.ID, continued.PreviousID = "large-branch", recent.ID
	continued.Rendered = cold.Rendered
	if err := store.Append(ctx, continued); err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Second)
	if err := store.Touch(ctx, cold.Access, cold.ID); err != nil {
		t.Fatal(err)
	}
	store.opts.MaxBytes = 250 << 10
	newConv, next := sqliteFixture("new")
	if err := store.Create(ctx, newConv, next); !errors.Is(err, ErrCapacity) {
		t.Fatalf("admission with pinned WAL = %v, want capacity", err)
	}
	if ok, err := store.maintain(ctx); !errors.Is(err, errCheckpointBusy) || ok {
		t.Fatalf("maintenance with pinned WAL = %v, %v", ok, err)
	}
	for _, existing := range []ResponseRecord{recent, cold} {
		if _, err := store.Get(ctx, existing.Access, existing.ID); err != nil {
			t.Fatalf("pinned checkpoint evicted %s: %v", existing.ID, err)
		}
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if ok, err := store.maintain(ctx); err != nil || !ok {
		t.Fatalf("maintenance after reader release: reclaimed=%v, err=%v", ok, err)
	}
	if err := store.Create(ctx, newConv, next); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Get(ctx, recent.Access, recent.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("least recently used response = %v, want not found", err)
	}
	if _, err := store.Get(ctx, cold.Access, cold.ID); err != nil {
		t.Fatalf("touched conversation was evicted: %v", err)
	}

	if ok, err := store.maintain(ctx); err != nil || !ok {
		t.Fatalf("checkpoint after admission: reclaimed=%v, err=%v", ok, err)
	}
	if size, err := store.PhysicalBytes(); err != nil || size >= store.opts.MaxBytes {
		t.Fatalf("physical bytes after reclaim = %d, err %v", size, err)
	}
}

func TestSQLiteDiskAdmissionAndRollback(t *testing.T) {
	ctx := t.Context()
	free := int64(0)
	store := openTestSQLite(t, filepath.Join(t.TempDir(), "state.db"), SQLiteOptions{
		MinFreeBytes: 1024, FreeBytes: func(string) (int64, error) { return free, nil },
	})
	conv, first := sqliteFixture("first")
	if err := store.Create(ctx, conv, first); !errors.Is(err, ErrCapacity) {
		t.Fatalf("low headroom: %v, want capacity", err)
	}
	free = 1 << 30
	if _, err := store.writer.ExecContext(ctx, "PRAGMA max_page_count = 1"); err != nil {
		t.Fatal(err)
	}
	large := first
	large.Rendered = []byte(`"` + strings.Repeat("x", 160<<10) + `"`)
	if err := store.Create(ctx, conv, large); !errors.Is(err, ErrCapacity) {
		t.Fatalf("SQLITE_FULL: %v, want capacity", err)
	}
	if _, err := store.writer.ExecContext(ctx, "PRAGMA max_page_count = 1048576"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.writer.ExecContext(ctx, `CREATE TRIGGER reject_test_insert BEFORE INSERT ON responses
		BEGIN SELECT RAISE(ABORT, 'fixture rollback'); END`); err != nil {
		t.Fatal(err)
	}
	if err := store.Create(ctx, conv, first); err == nil || !strings.Contains(err.Error(), "fixture rollback") {
		t.Fatalf("transaction injection = %v", err)
	}
	var rows int
	if err := store.writer.QueryRowContext(ctx, "SELECT count(*) FROM conversations").Scan(&rows); err != nil || rows != 0 {
		t.Fatalf("partial conversation after rollback: rows=%d, err=%v", rows, err)
	}
	if _, err := store.writer.ExecContext(ctx, "DROP TRIGGER reject_test_insert"); err != nil {
		t.Fatal(err)
	}
	if err := store.Create(ctx, conv, first); err != nil {
		t.Fatalf("retry after rollback: %v", err)
	}
}

func TestSQLiteFirstTurnCannotCommitPastCreateWindow(t *testing.T) {
	now := time.Now()
	store := openTestSQLite(t, filepath.Join(t.TempDir(), "state.db"), SQLiteOptions{
		Now: func() time.Time { return now }, CreateWindow: time.Minute,
	})
	conv, first := sqliteFixture("late")
	for _, user := range []string{"visitor", ""} {
		conv.User, first.User = user, user
		first.StartedAt = now.Add(-time.Minute)
		if err := store.Create(t.Context(), conv, first); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("stale first turn for user %q: %v", user, err)
		}
	}
}

func TestSQLiteForgetMarkersSurviveRestartAndExpire(t *testing.T) {
	ctx := t.Context()
	now := time.Now()
	path := filepath.Join(t.TempDir(), "state.db")
	opts := SQLiteOptions{Now: func() time.Time { return now }, CreateWindow: time.Minute}
	store := openTestSQLite(t, path, opts)
	first := createSQLiteFixture(t, store, "deleted")
	if err := store.DeleteUser(ctx, first.Access.Principal, first.User); err != nil {
		t.Fatal(err)
	}
	noMatch, late := sqliteFixture("late")
	noMatch.User, late.User, late.StartedAt = "never-stored", "never-stored", now
	if err := store.DeleteUser(ctx, late.Access.Principal, late.User); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	db := openTestSQLite(t, path, opts)
	if err := db.Delete(ctx, first.Access, first.ID); err != nil {
		t.Fatalf("reopened response deletion marker = %v", err)
	}
	if err := db.Create(ctx, noMatch, late); !errors.Is(err, ErrConversationDeleted) {
		t.Fatalf("reopened short fence = %v", err)
	}
	now = now.Add(time.Minute)
	if ok, err := db.maintain(ctx); err != nil || !ok {
		t.Fatalf("reclaim expired short fences = %v, %v", ok, err)
	}
	var short int
	if err := db.readers.QueryRowContext(ctx, "SELECT count(*) FROM forget_fences WHERE matched = 0").Scan(&short); err != nil || short != 0 {
		t.Fatalf("expired short fences = %d (%v)", short, err)
	}
	if err := db.Create(ctx, noMatch, late); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("first turn after short fence expiration = %v", err)
	}

	replacement, attempt := sqliteFixture("fresh")
	replacement.ID, attempt.ConversationID, attempt.StartedAt = first.ConversationID, first.ConversationID, now
	if err := db.Create(ctx, replacement, attempt); !errors.Is(err, ErrConversationDeleted) {
		t.Fatalf("reopened conversation tombstone = %v", err)
	}
	now = now.Add(deletionRetention)
	if _, err := db.Expire(ctx, now); err != nil {
		t.Fatal(err)
	}
	attempt.StartedAt = now
	if err := db.Create(ctx, replacement, attempt); err != nil {
		t.Fatalf("create after marker expiration = %v", err)
	}
}

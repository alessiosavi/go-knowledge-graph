package conversation

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func createLargeSQLiteConversation(t *testing.T, store ConversationStore) ResponseRecord {
	t.Helper()
	conv, rec := sqliteFixture("cold")
	rec.Rendered = []byte(`"` + strings.Repeat("x", 160<<10) + `"`)
	if err := store.Create(t.Context(), conv, rec); err != nil {
		t.Fatal(err)
	}
	return rec
}

func TestSQLiteRejectedCreateDoesNotEvict(t *testing.T) {
	ctx := t.Context()
	now := time.Now()
	db := openTestSQLite(t, filepath.Join(t.TempDir(), "agent.db"), SQLiteOptions{Now: func() time.Time { return now }})
	cold := createLargeSQLiteConversation(t, db)

	conv, pending := sqliteFixture("pending")
	conv.User, pending.User, pending.StartedAt = "forgotten-user", "forgotten-user", now
	now = now.Add(time.Second)
	if err := db.DeleteUser(ctx, pending.Access.Principal, pending.User); err != nil {
		t.Fatal(err)
	}
	db.opts.MaxBytes = 96 << 10
	if err := db.Create(ctx, conv, pending); !errors.Is(err, ErrConversationDeleted) {
		t.Fatalf("fenced create = %v, want ErrConversationDeleted", err)
	}
	if _, err := db.Get(ctx, cold.Access, cold.ID); err != nil {
		t.Fatalf("fenced create removed an unrelated conversation: %v", err)
	}
	fresh, attempt := sqliteFixture("fresh")
	if err := db.Create(ctx, fresh, attempt); !errors.Is(err, ErrCapacity) {
		t.Fatalf("create over physical limit = %v, want capacity", err)
	}
	if _, err := db.Get(ctx, cold.Access, cold.ID); err != nil {
		t.Fatalf("admission removed an unrelated conversation: %v", err)
	}
}

func TestSQLiteMaintenanceInvalidatesReplayCache(t *testing.T) {
	ctx := t.Context()
	db := openTestSQLite(t, filepath.Join(t.TempDir(), "agent.db"), SQLiteOptions{})
	cache := NewCache(db, 10, 4<<20)
	cold := createLargeSQLiteConversation(t, cache)
	if _, err := cache.Replay(ctx, cold.Access, cold.ID); err != nil {
		t.Fatal(err)
	}
	if len(cache.entries) != 1 {
		t.Fatal("cold replay was not cached")
	}
	db.opts.MaxBytes = 96 << 10
	if _, err := db.maintain(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := cache.Replay(ctx, cold.Access, cold.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("evicted replay returned %v, want ErrNotFound", err)
	}
	if len(cache.entries) != 0 {
		t.Fatalf("evicted shopper replay is unreachable yet still resident: %d cache entries", len(cache.entries))
	}
}

func TestSQLiteExpiryInvalidatesReplayCache(t *testing.T) {
	ctx := t.Context()
	now := time.Now()
	db := openTestSQLite(t, filepath.Join(t.TempDir(), "agent.db"), SQLiteOptions{Now: func() time.Time { return now }})
	cache := NewCache(db, 10, 4<<20)
	first := createSQLiteFixture(t, db, "expired")
	if _, err := cache.Replay(ctx, first.Access, first.ID); err != nil {
		t.Fatal(err)
	}
	if len(cache.entries) != 1 {
		t.Fatal("expected a cached replay before expiry")
	}
	if n, err := db.Expire(ctx, now); err != nil || n != 1 {
		t.Fatalf("expiry removed %d conversations: %v", n, err)
	}
	if len(cache.entries) != 0 {
		t.Fatalf("expired replay is still resident: %d cache entries", len(cache.entries))
	}
}

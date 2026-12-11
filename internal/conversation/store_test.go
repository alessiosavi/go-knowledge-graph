package conversation

import (
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// Faults are injected at the port boundary for every adapter. SQLite
// statement failures are exercised separately inside its transactions.
type contractStore struct {
	ConversationStore
	failure      *atomic.Pointer[error]
	beforeAppend func()
}

func (s contractStore) Head(ctx context.Context, access Access, id string) (Head, error) {
	if err := s.failure.Load(); err != nil {
		return Head{}, *err
	}
	return s.ConversationStore.Head(ctx, access, id)
}

func (s contractStore) Replay(ctx context.Context, access Access, id string) (Replay, error) {
	if err := s.failure.Load(); err != nil {
		return Replay{}, *err
	}
	return s.ConversationStore.Replay(ctx, access, id)
}

func (s contractStore) Append(ctx context.Context, rec ResponseRecord) error {
	s.beforeAppend()
	return s.ConversationStore.Append(ctx, rec)
}

func TestConversationStoreContract(t *testing.T) {
	for _, tc := range []struct {
		name           string
		sqlite, cached bool
	}{
		{name: "memory"},
		{name: "cached", cached: true},
		{name: "sqlite", sqlite: true},
		{name: "sqlite-cached", sqlite: true, cached: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			const createWindow = time.Minute
			now := time.Now()
			clock := func() time.Time { return now }
			var fail atomic.Pointer[error]
			var deleteBeforeAppend func()
			var adapter ConversationStore
			if tc.sqlite {
				adapter = openTestSQLite(t, filepath.Join(t.TempDir(), "state.db"), SQLiteOptions{Now: clock, Retention: time.Hour, CreateWindow: createWindow})
			} else {
				adapter = NewMemory(MemoryOptions{Now: clock, Retention: time.Hour, CreateWindow: createWindow})
			}
			var store ConversationStore = contractStore{
				ConversationStore: adapter, failure: &fail,
				beforeAppend: func() {
					if deleteBeforeAppend != nil {
						deleteBeforeAppend()
					}
				},
			}
			if tc.cached {
				store = NewCache(store, 10, 64<<10)
			}
			check := func(got, want error) {
				t.Helper()
				if !errors.Is(got, want) {
					t.Fatalf("got %v, want %v", got, want)
				}
			}
			access := Access{Principal: Principal{Source: "edge", Name: "direct"}, Domain: "shop"}
			forgotten := ResponseRecord{Access: access, User: "first-visit", StartedAt: now}
			check(store.DeleteUser(ctx, access.Principal, forgotten.User), nil)
			check(store.CheckWrite(ctx, forgotten), ErrConversationDeleted)
			other := forgotten
			other.Access.Principal.Source = "direct"
			check(store.CheckWrite(ctx, other), nil)
			now = now.Add(time.Second)
			forgotten.StartedAt = now
			check(store.CheckWrite(ctx, forgotten), nil)

			conv := Conversation{ID: "conv", Access: access, User: "visitor"}
			root := ResponseRecord{ID: "root", ConversationID: conv.ID, Access: access, User: conv.User, StartedAt: now,
				Turn: Turn{Input: "first", Cards: []string{"a", "b"}}, Rendered: []byte(`{"output_text":"hello"}`)}
			check(store.Create(ctx, conv, root), nil)
			check(store.Create(ctx, conv, root), ErrConflict)
			root.Rendered[0] = 'x'
			root.Turn.Cards[0] = "changed"
			found, err := store.Get(ctx, access, "root")
			check(err, nil)
			if found.Turn.Cards[0] != "a" || found.Rendered[0] != '{' {
				t.Fatal("adapter kept mutable caller data")
			}
			found.Turn.Cards[0] = "changed"
			for _, other := range []Access{
				{Principal: Principal{Source: "direct", Name: "direct"}, Domain: "shop"},
				{Principal: Principal{Source: "edge", Name: "other"}, Domain: "shop"},
				{Principal: access.Principal, Domain: "other"},
			} {
				_, err := store.Get(ctx, other, "root")
				check(err, ErrNotFound)
				_, err = store.Replay(ctx, other, "root")
				check(err, ErrNotFound)
				_, err = store.ReplayPage(ctx, other, "root", ReplayCursor{})
				check(err, ErrNotFound)
				check(store.Delete(ctx, other, "root"), ErrNotFound)
			}
			branch := func(id string) ResponseRecord {
				return ResponseRecord{ID: id, ConversationID: conv.ID, PreviousID: "root", Access: access, User: conv.User,
					StartedAt: now, Turn: Turn{Input: id}}
			}
			missing := branch("missing")
			missing.PreviousID = "unknown"
			check(store.Append(ctx, missing), ErrNotFound)
			check(store.Append(ctx, branch("left")), nil)
			check(store.Append(ctx, branch("right")), nil)
			assertReplay := func(id string, want ...string) {
				t.Helper()
				r, err := store.Replay(ctx, access, id)
				check(err, nil)
				var turns []string
				for _, turn := range r.Turns {
					turns = append(turns, turn.Input)
				}
				if !reflect.DeepEqual(turns, want) {
					t.Fatalf("%s replay = %v, want %v", id, turns, want)
				}
			}
			assertReplay("left", "first", "left")
			assertReplay("right", "first", "right")
			check(store.SaveCheckpoint(ctx, conv.ID, "left", Checkpoint{Summary: "summary"}), nil)
			assertReplay("left", "left")
			assertReplay("right", "first", "right")
			r, err := store.Replay(ctx, access, "left")
			check(err, nil)
			if r.Checkpoint == nil || r.Checkpoint.Summary != "summary" {
				t.Fatalf("checkpoint = %+v", r.Checkpoint)
			}
			page, err := store.ReplayPage(ctx, access, "left", ReplayCursor{})
			check(err, nil)
			if page.Next != (ReplayCursor{}) || !reflect.DeepEqual(page.Replay, r) {
				t.Fatalf("single replay page = %+v, want %+v", page, r)
			}
			r.Checkpoint.Summary = "changed"
			r, err = store.Replay(ctx, access, "left")
			check(err, nil)
			if r.Checkpoint.Summary != "summary" {
				t.Fatal("caller mutated the replay")
			}

			fault := errors.New("simulated failure")
			fail.Store(&fault)
			_, err = store.Replay(ctx, access, "left")
			check(err, fault)
			fail.Store(nil)
			deleteBeforeAppend = func() { check(store.Delete(ctx, Access{Principal: access.Principal}, "right"), nil) }
			check(store.Append(ctx, branch("late")), ErrConversationDeleted)
			deleteBeforeAppend = nil
			check(store.Delete(ctx, access, "right"), nil)
			_, err = store.Replay(ctx, access, "left")
			check(err, ErrNotFound)

			newConv, newRoot := conv, root
			newConv.ID, newRoot.ID, newRoot.ConversationID = "new", "new", "new"
			check(store.DeleteUser(ctx, access.Principal, conv.User), nil)
			check(store.Create(ctx, newConv, newRoot), ErrConversationDeleted)
			now = now.Add(time.Second)
			newRoot.StartedAt = now
			check(store.Create(ctx, newConv, newRoot), nil)
			assertReplay("new", "first")
			unkeyed, first := sqliteFixture("unkeyed")
			unkeyed.Access, first.Access = access, access
			unkeyed.User, first.User = "", ""
			first.StartedAt = now.Add(-createWindow)
			check(store.CheckWrite(ctx, first), context.DeadlineExceeded)
			check(store.Create(ctx, unkeyed, first), context.DeadlineExceeded)
			_, err = store.Get(ctx, first.Access, first.ID)
			check(err, ErrNotFound)
			first.StartedAt = first.StartedAt.Add(time.Nanosecond)
			check(store.CheckWrite(ctx, first), nil)
			check(store.Create(ctx, unkeyed, first), nil)
			check(store.Delete(ctx, first.Access, first.ID), nil)

			now = now.Add(30 * time.Minute)
			check(store.Touch(ctx, access, "new"), nil)
			now = now.Add(45 * time.Minute)
			assertReplay("new", "first")
			now = now.Add(15 * time.Minute)
			_, err = store.Replay(ctx, access, "new")
			check(err, ErrNotFound)
			n, err := store.Expire(ctx, now.Add(-time.Hour))
			check(err, nil)
			if n != 1 {
				t.Fatalf("expired %d conversations, want 1", n)
			}
		})
	}
}

func TestConversationForgetFenceExpiry(t *testing.T) {
	const window = time.Minute
	now := time.Now()
	ctx := t.Context()
	store := NewMemory(MemoryOptions{Now: func() time.Time { return now }, MaxRecords: 1, CreateWindow: window})
	access := Access{Principal: Principal{Name: "caller"}, Domain: "shop"}
	forget := func(user string) {
		t.Helper()
		if err := store.DeleteUser(ctx, access.Principal, user); err != nil {
			t.Fatal(err)
		}
	}
	forget("swept")
	forget("accessed")
	record := ResponseRecord{ID: "first", ConversationID: "conv", Access: access, User: "accessed", StartedAt: now}
	conv := Conversation{ID: record.ConversationID, Access: access, User: record.User}
	if err := store.Create(ctx, conv, record); !errors.Is(err, ErrConversationDeleted) {
		t.Fatalf("live short fence: create error = %v", err)
	}

	now = now.Add(window)
	if err := store.Create(ctx, conv, record); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("after fence expiry: stale create error = %v, want deadline exceeded", err)
	}
	if _, ok := store.shortFences[userBinding{access.Principal, record.User}]; ok {
		t.Fatal("create did not evict the accessed expired fence")
	}

	if _, err := store.Expire(ctx, now.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	if len(store.shortFences) != 0 {
		t.Fatal("expiry sweep retained expired fences")
	}
	record.StartedAt = now
	if err := store.Create(ctx, conv, record); err != nil {
		t.Fatalf("fresh create after sweep: %v", err)
	}

	now = now.Add(time.Second)
	forget(record.User)
	matchedAt := now
	now = now.Add(window)
	forget(record.User)
	now = now.Add(window)
	if err := store.CheckWrite(ctx, record); !errors.Is(err, ErrConversationDeleted) {
		t.Fatalf("after the repeat forget's short fence expires: %v, want the matched fence to block", err)
	}

	now = matchedAt.Add(deletionRetention)
	if _, err := store.Expire(ctx, now); err != nil {
		t.Fatal(err)
	}
	if len(store.matchedFences) != 0 || len(store.tombstones) != 0 {
		t.Fatal("sweep retained expired matched fences or deletion markers")
	}
}

func TestNoMatchForgetExpiresPromptly(t *testing.T) {
	ctx := t.Context()
	now := time.Now()
	const window = 6 * time.Second
	m := NewMemory(MemoryOptions{MaxRecords: 1, CreateWindow: window, Now: func() time.Time { return now }})
	principal := Principal{Source: "edge", Name: "fixture"}
	for _, user := range []string{"canceled-one", "canceled-two"} {
		started := now
		now = now.Add(time.Millisecond)
		if err := m.DeleteUser(ctx, principal, user); err != nil {
			t.Fatal(err)
		}
		conv := Conversation{ID: user, Access: Access{Principal: principal, Domain: "catalog"}, User: user}
		first := ResponseRecord{ID: user, ConversationID: conv.ID, Access: conv.Access, User: user, StartedAt: started}
		if err := m.Create(ctx, conv, first); !errors.Is(err, ErrConversationDeleted) {
			t.Fatalf("the forget must still fence a preexisting attempt: %v", err)
		}
	}
	now = now.Add(window)
	if expired, err := m.Expire(ctx, now); err != nil || expired != 0 {
		t.Fatalf("expected no stored conversations, got %d expired and err %v", expired, err)
	}
	conv := Conversation{ID: "fresh", Access: Access{Principal: principal, Domain: "catalog"}, User: "fresh"}
	first := ResponseRecord{ID: "fresh", ConversationID: conv.ID, Access: conv.Access, User: conv.User, StartedAt: now}
	if err := m.Create(ctx, conv, first); err != nil {
		t.Fatalf("fresh create after no-match forgets expired: %v", err)
	}
}

func TestConversationCacheCoalescesAndBounds(t *testing.T) {
	synctest.Test(t, testConversationCacheCoalescesAndBounds)
}

func testConversationCacheCoalescesAndBounds(t *testing.T) {
	ctx := t.Context()
	release := make(chan struct{})
	var loads atomic.Int32
	memory := NewMemory(MemoryOptions{Before: func(ctx context.Context, op Operation) error {
		if op != OpReplay {
			return nil
		}
		loads.Add(1)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-release:
			return nil
		}
	}})
	access := Access{Principal: Principal{Source: "edge", Name: "caller"}, Domain: "shop"}
	for _, id := range []string{"a", "b", "c"} {
		conv := Conversation{ID: id, Access: access}
		record := ResponseRecord{ID: id, ConversationID: id, Access: access, Turn: Turn{Input: "hello"}}
		if err := memory.Create(ctx, conv, record); err != nil {
			t.Fatal(err)
		}
	}
	cache := NewCache(memory, 2, 64<<10)
	const waiters = 8
	results := make(chan error, waiters)
	for range waiters {
		go func() {
			_, err := cache.Replay(ctx, access, "a")
			results <- err
		}()
	}
	synctest.Wait()
	if got := loads.Load(); got != 1 {
		t.Errorf("coalesced %d concurrent reads into %d underlying loads", waiters, got)
	}
	close(release)
	for range waiters {
		if err := <-results; err != nil {
			t.Fatal(err)
		}
	}
	oneEntry := cache.bytes
	for _, id := range []string{"b", "a", "c"} {
		if _, err := cache.Replay(ctx, access, id); err != nil {
			t.Fatal(err)
		}
	}
	if cache.lru.Len() != 2 || cache.lru.Back().Value.(cacheEntry).key.id != "a" || cache.lru.Front().Value.(cacheEntry).key.id != "c" {
		t.Fatal("entry cap did not evict the least recently used response")
	}
	cache = NewCache(memory, 10, oneEntry)
	for _, id := range []string{"a", "b"} {
		if _, err := cache.Replay(ctx, access, id); err != nil {
			t.Fatal(err)
		}
	}
	if cache.lru.Len() != 1 || cache.bytes > oneEntry {
		t.Fatal("decoded byte cap did not evict the prior response")
	}
	cache = NewCache(memory, 10, oneEntry-1)
	if _, err := cache.Replay(ctx, access, "a"); err != nil || cache.lru.Len() != 0 {
		t.Fatalf("oversized replay should bypass the cache, got %v and %d entries", err, cache.lru.Len())
	}
}

func TestConversationMemoryFaults(t *testing.T) {
	for _, fault := range []error{ErrNotFound, errors.New("simulated storage error"), context.DeadlineExceeded} {
		t.Run(fault.Error(), func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			store := NewMemory(MemoryOptions{Before: func(ctx context.Context, op Operation) error {
				if op == OpCreate {
					if fault == context.DeadlineExceeded {
						// A paused operation observes cancellation before it commits.
						cancel()
						<-ctx.Done()
						return nil
					}
					return fault
				}
				return nil
			}})
			access := Access{Principal: Principal{Name: "caller"}, Domain: "shop"}
			err := store.Create(ctx, Conversation{ID: "conversation", Access: access},
				ResponseRecord{ID: "answer", ConversationID: "conversation", Access: access})
			want := fault
			if fault == context.DeadlineExceeded {
				want = context.Canceled
			}
			if !errors.Is(err, want) {
				t.Fatalf("create error = %v, want %v", err, want)
			}
			if _, err := store.Get(t.Context(), access, "answer"); !errors.Is(err, ErrNotFound) {
				t.Fatalf("failed create left a record: %v", err)
			}
		})
	}
}

func TestReviewerDeleteReclaimsRecordSlot(t *testing.T) {
	now := time.Now()
	store := NewMemory(MemoryOptions{MaxRecords: 1, Now: func() time.Time { return now }})
	ctx := t.Context()
	access := Access{Principal: Principal{Name: "alice"}, Domain: "shop"}

	create := func(id string) error {
		return store.Create(ctx, Conversation{ID: id, Access: access},
			ResponseRecord{ID: id, ConversationID: id, Access: access, StartedAt: now})
	}
	if err := create("first"); err != nil {
		t.Fatal(err)
	}
	if err := store.Delete(ctx, access, "first"); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"second", "third", "fourth"} {
		if err := create(id); err != nil {
			t.Fatalf("deletion markers consume the sole storage slot: %v", err)
		}
		if err := store.Delete(ctx, access, id); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.Delete(ctx, access, "first"); err != nil {
		t.Fatalf("repeat deletion should stay idempotent while its tombstone lives: %v", err)
	}
	now = now.Add(deletionRetention)
	if err := store.Delete(ctx, access, "first"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("repeat deletion after marker expiry: %v", err)
	}
	if err := create("second"); err != nil {
		t.Fatalf("expired marker still holds the response ID: %v", err)
	}
}

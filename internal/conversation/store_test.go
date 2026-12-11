package conversation

import (
	"context"
	"errors"
	"reflect"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestConversationStoreContract(t *testing.T) {
	for _, cached := range []bool{false, true} {
		name := "memory"
		if cached {
			name = "cached"
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			now := time.Now()
			var fail atomic.Pointer[error]
			var deleteBeforeAppend func()
			memory := NewMemory(MemoryOptions{Now: func() time.Time { return now }, Retention: time.Hour,
				Before: func(ctx context.Context, op Operation) error {
					if err := fail.Load(); err != nil {
						return *err
					}
					if op == OpAppend && deleteBeforeAppend != nil {
						deleteBeforeAppend()
					}
					return nil
				},
			})
			var store ConversationStore = memory
			if cached {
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
			release, err := store.ReserveUser(ctx, access.Principal, conv.User)
			check(err, nil)
			defer release()
			check(store.DeleteUser(ctx, access.Principal, conv.User), nil)
			check(store.Create(ctx, newConv, newRoot), ErrConversationDeleted)
			now = now.Add(time.Second)
			newRoot.StartedAt = now
			check(store.Create(ctx, newConv, newRoot), nil)
			assertReplay("new", "first")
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
	forget("keyed")
	forget("overflow")
	record := ResponseRecord{ID: "first", ConversationID: "conv", Access: access, User: "overflow", StartedAt: now}
	conv := Conversation{ID: record.ConversationID, Access: access, User: record.User}
	if err := store.Create(ctx, conv, record); !errors.Is(err, ErrConversationDeleted) {
		t.Fatalf("live overflow fence: create error = %v", err)
	}

	now = now.Add(window)
	if err := store.Create(ctx, conv, record); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("after fence expiry: stale create error = %v, want deadline exceeded", err)
	}
	if len(store.shortFences.entries) != 0 || len(store.shortFences.overflow) != 0 {
		t.Fatal("create did not evict expired fences on access")
	}

	forget("keyed")
	forget("overflow")
	now = now.Add(window)
	if _, err := store.Expire(ctx, now.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	if len(store.shortFences.entries) != 0 || len(store.shortFences.overflow) != 0 {
		t.Fatal("expiry sweep retained expired fences")
	}
	record.StartedAt = now
	if err := store.Create(ctx, conv, record); err != nil {
		t.Fatalf("fresh create after sweep: %v", err)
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
	now = now.Add(time.Hour)
	if _, err := store.Expire(ctx, now.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := create("second"); err != nil {
		t.Fatalf("deleted record still consumes sole storage slot: %v", err)
	}
	if err := store.Delete(ctx, access, "first"); err != nil {
		t.Fatalf("repeat deletion should stay idempotent while its tombstone lives: %v", err)
	}
}

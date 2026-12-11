package conversation

import (
	"errors"
	"testing"
	"time"
)

// An access that hits an active matched fence still reclaims the same key's
// expired short fence.
func TestFenceAccessExpiresBothKinds(t *testing.T) {
	ctx := t.Context()
	start := time.Now()
	now := start
	window := time.Minute
	m := NewMemory(MemoryOptions{CreateWindow: window, Now: func() time.Time { return now }})
	access := Access{Principal: Principal{Source: "fixture", Name: "review"}, Domain: "catalog"}
	key := userBinding{access.Principal, "customer"}
	forget := func() {
		t.Helper()
		if err := m.DeleteUser(ctx, key.principal, key.user); err != nil {
			t.Fatal(err)
		}
	}
	forget()
	now = start.Add(time.Second)
	first := ResponseRecord{ID: "root", ConversationID: "conversation", Access: access, User: key.user, StartedAt: now}
	if err := m.Create(ctx, Conversation{ID: first.ConversationID, Access: access, User: key.user}, first); err != nil {
		t.Fatal(err)
	}
	first.StartedAt = start.Add(window - 2*time.Second)
	now = start.Add(window - time.Second)
	forget()
	now = start.Add(window)
	if err := m.CheckWrite(ctx, first); !errors.Is(err, ErrConversationDeleted) {
		t.Fatalf("matched forget should still block an in-window first turn: %v", err)
	}
	if _, ok := m.shortFences[key]; ok {
		t.Fatal("same-key access retained the expired short fence")
	}
}

func TestMatchedFenceExpiresOnAccess(t *testing.T) {
	ctx := t.Context()
	now := time.Now()
	m := NewMemory(MemoryOptions{Now: func() time.Time { return now }})
	access := Access{Principal: Principal{Source: "fixture", Name: "review"}, Domain: "catalog"}
	first := ResponseRecord{ID: "root", ConversationID: "conversation", Access: access, User: "customer", StartedAt: now}
	if err := m.Create(ctx, Conversation{ID: first.ConversationID, Access: access, User: first.User}, first); err != nil {
		t.Fatal(err)
	}
	if err := m.DeleteUser(ctx, access.Principal, first.User); err != nil {
		t.Fatal(err)
	}
	now = now.Add(deletionRetention)
	first.StartedAt = now
	if err := m.CheckWrite(ctx, first); err != nil {
		t.Fatal(err)
	}
	if len(m.matchedFences) != 0 {
		t.Fatal("same-key access retained the expired matched fence")
	}
}

package graph

import (
	"context"
	"testing"
	"testing/synctest"
	"time"
)

func TestEntityNameRetryBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		st := &Store{}
		parent, stop := context.WithTimeout(t.Context(), 0)
		defer stop()
		child, cancel := context.WithTimeoutCause(parent, time.Second, errEntityDiscoveryBudget)
		defer cancel()
		if st.entityNameSnapshot(child) != nil || st.entityNames.current.Load() != nil {
			t.Fatal("caller deadline suppressed other callers")
		}
		timeout, release := context.WithTimeoutCause(t.Context(), 0, errEntityDiscoveryBudget)
		defer release()
		if st.entityNameSnapshot(timeout) != nil {
			t.Fatal("unexpected snapshot")
		}
		cached := st.entityNameSnapshot(t.Context())
		if cached == nil || cached.exact != nil || time.Until(cached.until) != 30*time.Second {
			t.Fatalf("missing retry backoff: %+v", cached)
		}
	})
}

func TestScopedEntityDiscovery(t *testing.T) {
	st := foldIntegrationStore(t)
	st.vocabulary = &nameVocabulary{words: map[string]bool{"the": true}}
	foldTestWrite(t, st, `CREATE (:Entity {id:'a',key:'a',domain:'shop',name:'Orbelux',aliases:['Heliokit']}),
 (:Entity {id:'b',key:'b',domain:'other',name:'Orbelux',aliases:['Heliokit']})`, nil)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if st.entityNameSnapshot(ctx) != nil || st.entityNames.current.Load() != nil {
		t.Fatal("cancelled caller poisoned name cache")
	}
	for _, q := range []string{"heliokit", "helioikt", "orbelxu"} {
		rows, err := st.EntityTextSearchIn(t.Context(), q, Exact("shop"), 10)
		if err != nil || len(rows) != 1 || rows[0].ID != "a" {
			t.Fatalf("query %q got %v err %v", q, rows, err)
		}
	}
	if err := st.SetEntityAliases(t.Context(), "a", nil); err != nil {
		t.Fatal(err)
	}
	rows, err := st.EntityTextSearchIn(t.Context(), "heliokit", Exact("shop"), 10)
	if err != nil || len(rows) != 0 {
		t.Fatal("stale alias", rows, err)
	}
}

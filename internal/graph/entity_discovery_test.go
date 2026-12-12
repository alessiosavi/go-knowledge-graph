package graph

import (
	"context"
	"fmt"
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
		if st.entityNameSnapshot(child, "shop") != nil || st.entityNames.partition("shop").current.Load() != nil {
			t.Fatal("caller deadline suppressed other callers")
		}
		timeout, release := context.WithTimeoutCause(t.Context(), 0, errEntityDiscoveryBudget)
		defer release()
		if st.entityNameSnapshot(timeout, "shop") != nil {
			t.Fatal("unexpected snapshot")
		}
		cached := st.entityNameSnapshot(t.Context(), "shop")
		if cached == nil || cached.exact != nil || time.Until(cached.until) != 30*time.Second {
			t.Fatalf("missing retry backoff: %+v", cached)
		}
	})
}

func TestScopedEntityDiscovery(t *testing.T) {
	st := foldIntegrationStore(t)
	foldTestWrite(t, st, `CREATE (:Entity {id:'a',key:'a',domain:'shop',name:'Orbelux',aliases:['Heliokit']}),
 (:Entity {id:'b',key:'b',domain:'other',name:'Orbelux',aliases:['Heliokit']})`, nil)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if st.entityNameSnapshot(ctx, "shop") != nil || st.entityNames.partition("shop").current.Load() != nil {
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

func TestNamePartitionsDoNotEvictSmallerDomain(t *testing.T) {
	var c entityNameCache
	first := c.partition("first")
	for _, key := range []string{"second", "third", "fourth", "fifth"} {
		c.partition(key)
	}
	if len(c.partitions) != 4 || c.partitions["first"] == first {
		t.Fatal("unbounded entity cache")
	}
	indexes := indexNames(t.Context(), 500, func(i int) namedFields {
		if i == 0 {
			return namedFields{domain: "small", primary: []string{"lumora"}}
		}
		return namedFields{domain: "large", primary: []string{fmt.Sprintf("label%d", i)}}
	}, true, 4096)
	if indexes["small"] == nil || indexes["large"] != nil {
		t.Fatal("oversized domain changed small domain eligibility")
	}
}

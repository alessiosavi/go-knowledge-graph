package graph

import (
	"context"
	"crypto/rand"
	"testing"
	"time"
)

func TestDeprecatedRouteUsagePersistence(t *testing.T) {
	st := scopedReadTestStore(t)
	ctx := t.Context()
	route := "/deprecated-test/" + rand.Text()
	unused := route + "/unused"
	t.Cleanup(func() {
		if err := st.runWrite(context.Background(), `MATCH (m:GkgMeta {id:$id}) DELETE m`,
			map[string]any{"id": deprecatedRouteMetaPrefix + route}); err != nil {
			t.Error(err)
		}
	})
	last := time.Date(2026, 12, 11, 12, 0, 3, 500000000, time.UTC)
	for _, batch := range []DeprecatedRouteUsage{
		{LastCallAt: last, Count: 3},
		{LastCallAt: last.Add(-time.Second), Count: 2},
	} {
		if err := st.AddDeprecatedRouteCalls(ctx, route, batch); err != nil {
			t.Fatal(err)
		}
	}
	got, err := st.DeprecatedRoutes(ctx, []string{route, unused})
	want := DeprecatedRouteUsage{LastCallAt: last, Count: 5}
	if err != nil || len(got) != 1 || got[route] != want {
		t.Fatalf("persisted routes = %v, %v, want %s: %+v", got, err, route, want)
	}
}

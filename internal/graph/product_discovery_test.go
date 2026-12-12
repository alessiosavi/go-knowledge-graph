package graph

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"
)

func TestProductDiscovery(t *testing.T) {
	idx := ProductLinkIndex{}
	budget := productLinkBudget{maxRows: 100}
	for _, p := range []Product{
		{ID: "one", Title: "Crystél-Kit", Domain: "a"},
		{ID: "two", Title: "Crystel-Kit", Domain: "b"},
		{ID: "ambiguous", Title: "Sto-Ne", Domain: "a"},
		{ID: "numeric", Title: "Crystel42", Domain: "a"},
	} {
		idx.addProductSearchRow(p, &budget)
	}
	lex := &nameVocabulary{words: map[string]bool{"stone": true, "kit": true, "crystol": true}}
	idx.discovery = buildNameIndexes(t.Context(), idx.searchRows, lex, 1<<20)
	for _, tc := range []struct {
		q, id, kind string
		amb         bool
	}{
		{"crystelkit", "one", "separator", false},
		{"crystle", "one", "edit", false},
		{"stone", "ambiguous", "separator", true},
		{"crystol", "", "", false}, {"crystel43", "", "", false}, {"kit", "", "", false},
	} {
		got, err := idx.discover(t.Context(), tc.q, "a", 5)
		if err != nil || got.Partial {
			t.Fatal(err, got)
		}
		if tc.id == "" {
			if len(got.Names) != 0 {
				t.Errorf("%q unexpected %+v", tc.q, got)
			}
			continue
		}
		if len(got.Names) != 1 || got.Names[0].Product.ID != tc.id || got.Names[0].Match != tc.kind || got.Names[0].Ambiguous != tc.amb {
			t.Errorf("%q %+v", tc.q, got)
		}
	}
	synctest.Test(t, func(t *testing.T) {
		short, cancel := context.WithTimeout(t.Context(), 2*time.Millisecond)
		defer cancel()
		got, err := idx.discover(short, "crystel kit", "a", 5)
		if err != nil || !got.Partial || len(got.Names) != 0 || len(got.Base) != 1 || got.Base[0].Match != "exact" {
			t.Fatal("optional timeout lost exact match", got, err)
		}
	})
	idx.discovery = buildNameIndexes(t.Context(), idx.searchRows, lex, 1)
	got, err := idx.discover(t.Context(), "crystel kit", "a", 5)
	if err != nil || !got.Partial || len(got.Base) != 1 || got.Base[0].Match != "exact" {
		t.Fatal(got, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := idx.discover(ctx, "crystel", "a", 5); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

func TestDiscoveryCatalogueRefresh(t *testing.T) {
	f := newPushFixtureWithFeature(t, "catalogue_code")
	f.store.vocabulary = &nameVocabulary{words: map[string]bool{"kit": true}}
	f.snapshot(pushA, 1, "imported", pushRecord(pushOne, "Lunaris Kit", "null", `{"scalar":"AA12345"}`))
	d, err := f.store.DiscoverProducts(t.Context(), "Lunairs", "", 5)
	if err != nil || len(d.Names) != 1 {
		t.Fatal(d, err)
	}
	d, err = f.store.DiscoverProducts(t.Context(), "AA12345", "", 5)
	if err != nil || len(d.Base) != 1 || d.Base[0].Match != "code" {
		t.Fatal(d, err)
	}
	f.snapshot(pushA, 2, "imported", pushRecord(pushOne, "Aurora", "null", `{"scalar":"BB12345"}`))
	d, err = f.store.DiscoverProducts(t.Context(), "Lunairs", "", 5)
	if err != nil || len(d.Names) != 0 {
		t.Fatal(d, err)
	}
}

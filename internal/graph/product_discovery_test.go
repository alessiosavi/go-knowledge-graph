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
	idx.discovery = buildNameIndexes(t.Context(), idx.searchRows, true, 1<<20)
	for _, tc := range []struct {
		q, id, kind string
		amb         bool
	}{
		{"crystelkit", "one", "separator", true},
		{"crystle", "one", "edit", true},
		{"stone", "ambiguous", "separator", true},
		{"crystol", "one", "edit", true}, {"crystel43", "", "", false}, {"kit", "", "", false},
	} {
		got, err := idx.DiscoverProducts(t.Context(), tc.q, "a", 5)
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
		got, err := idx.DiscoverProducts(short, "crystel kit", "a", 5)
		if err != nil || !got.Partial || len(got.Names) != 0 || len(got.Base) != 1 || got.Base[0].Match != "exact" {
			t.Fatal("optional timeout lost exact match", got, err)
		}
	})
	idx.discovery = buildNameIndexes(t.Context(), idx.searchRows, true, 1)
	got, err := idx.DiscoverProducts(t.Context(), "crystel kit", "a", 5)
	if err != nil || !got.Partial || len(got.Base) != 1 || got.Base[0].Match != "exact" {
		t.Fatal(got, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := idx.DiscoverProducts(ctx, "crystel", "a", 5); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

func TestDiscoveryCatalogueRefresh(t *testing.T) {
	f := newPushFixtureWithFeature(t, "catalogue_code")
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

func TestMergeProductNames(t *testing.T) {
	ordinary := ProductSuggestion{Product: Product{ID: "ordinary"}, Match: "meaning"}
	possibility := ProductSuggestion{Product: Product{ID: "candidate"}, Match: "separator", Ambiguous: true, strength: 3}
	names := []ProductSuggestion{possibility}
	if got := MergeProductNames([]ProductSuggestion{ordinary}, names, 1); len(got) != 1 || got[0].Product.ID != "ordinary" {
		t.Fatal("ambiguous candidate displaced the ordinary interpretation", got)
	}
	alsoMeaning := ProductSuggestion{Product: possibility.Product, Match: "meaning"}
	got := MergeProductNames([]ProductSuggestion{alsoMeaning, ordinary}, names, 3)
	if len(got) != 2 || !got[0].Ambiguous || got[0].Match != "separator" || got[1].Product.ID != "ordinary" {
		t.Fatal("duplicate lost its warning or displaced a result", got)
	}
	ordinary.Match = "code"
	names[0].Ambiguous = false
	if got := MergeProductNames([]ProductSuggestion{ordinary}, names, 1); len(got) != 1 || got[0].Match != "code" {
		t.Fatal("explicit code displaced", got)
	}
}

func TestNameModelSuffix(t *testing.T) {
	for _, tc := range []struct {
		query, title string
		conflict     bool
	}{
		{"crystle 22", "crystel 21", true},
		{"crystle 22", "crystel 22", false},
		{"crystle x", "crystel xx", false},
		{"crystle x", "crystel zz", true},
	} {
		if got := conflictsWithSuffix(ProductSearchTokens(tc.query), "crystle", ProductSearchTokens(tc.title)); got != tc.conflict {
			t.Errorf("%q vs %q: conflict %t", tc.query, tc.title, got)
		}
	}
}

func TestUnknownSpellingWithoutDictionary(t *testing.T) {
	index := ProductLinkIndex{}
	budget := productLinkBudget{maxRows: 100}
	index.addProductSearchRow(Product{ID: "first", Domain: "a", Title: "Lunaris Kit", Brand: "Qopal"}, &budget)
	index.searchRows[0].aliases = [][]string{{"orbital"}}
	index.addProductSearchRow(Product{ID: "foreign", Domain: "b", Title: "Lunairs"}, &budget)
	index.discovery = buildNameIndexes(t.Context(), index.searchRows, true, 1<<20)
	for _, q := range []string{"Lunairs", "Qopla", "Oribtal"} {
		d, err := index.DiscoverProducts(t.Context(), q, "a", 3)
		if err != nil || len(d.Names) != 1 || d.Names[0].Product.ID != "first" || !d.Names[0].Ambiguous {
			t.Fatal(q, d, err)
		}
	}
}
func TestExactCodeAndNumericSuffixPreservation(t *testing.T) {
	index := ProductLinkIndex{}
	p := Product{ID: "first", Domain: "a", Title: "Lunaris 123"}
	budget := productLinkBudget{maxRows: 50}
	index.addProductSearchRow(p, &budget)
	index.discovery = buildNameIndexes(t.Context(), index.searchRows, true, 1<<20)
	index.code = BuildProductMentionIndex([]ProductIdentifierObservation{{Product: p, Feature: "catalogue_code", ValueFold: new("LX12345")}})
	d, err := index.DiscoverProducts(t.Context(), "LX12345", "a", 5)
	if err != nil || len(d.Base) != 1 || d.Base[0].Match != "code" {
		t.Fatal(d, err)
	}
	for _, q := range []string{"LX12354", "Lunairs 124", "Lunaris124"} {
		d, err := index.DiscoverProducts(t.Context(), q, "a", 5)
		if err != nil || len(d.Names) != 0 {
			t.Fatal(q, d, err)
		}
	}
}

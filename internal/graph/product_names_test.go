package graph

import (
	"errors"
	"reflect"
	"testing"

	"github.com/alessiosavi/go-knowledge-graph/internal/graph/graphtest/namecontract"
)

func TestProductNameSnapshotContract(t *testing.T) {
	const domain = "catalog"
	rows, cases := namecontract.Catalogue("snapshot", domain, "other")
	index := &productNameIndex{maxRows: maxProductNameRows, maxBytes: maxProductNameBytes}
	for _, row := range rows {
		index.add(Product{ID: row.ID, ProductID: row.ProductID, Store: row.Store, Domain: row.Domain, Title: row.Title})
	}
	for _, tc := range cases {
		t.Run(tc.Name, func(t *testing.T) {
			got, err := index.match(t.Context(), tc.Question, domain)
			var want ProductNameMatches
			for _, name := range tc.Want {
				match := ProductNameMatch{Span: name.Span, Total: name.Total}
				for _, p := range name.Products {
					match.Products = append(match.Products, Product{ID: p.ID, ProductID: p.ProductID, Store: p.Store, Domain: p.Domain, Title: p.Title})
				}
				want = append(want, match)
			}
			if err != nil || !reflect.DeepEqual(got, want) {
				t.Fatalf("match(%q) = %+v, %v; want %+v", tc.Question, got, err, want)
			}
		})
	}
}

func TestProductNamesLazyAndIndependent(t *testing.T) {
	for _, tc := range []struct {
		name          string
		rows, bytes   int
		wantTooLarge  bool
		wantSourceCap bool
	}{
		{"fits", maxProductNameRows, maxProductNameBytes, false, false},
		{"row overflow", 1, maxProductNameBytes, true, true},
		{"source byte overflow", maxProductNameRows, 1, true, true},
		{"prefix byte overflow", maxProductNameRows, 800, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			names := &productNameIndex{maxRows: tc.rows, maxBytes: tc.bytes}
			index := &ProductLinkIndex{names: names}
			budget := productLinkBudget{maxRows: 2}
			for _, p := range []Product{
				{ID: "a", Domain: "catalog", Title: "One-Step"},
				{ID: "b", Domain: "catalog", Title: "One-Step Extra"},
			} {
				index.addProductSearchRow(p, &budget)
				names.add(p)
			}
			words := []string{"one", "step"}
			before, err := index.searchProducts(ctx, words, "catalog", 2)
			if err != nil || len(before) != 2 || names.done != nil || names.sourceCapped != tc.wantSourceCap {
				t.Fatalf("before names lookup: hits=%v error=%v built=%t source capped=%t", before, err, names.done != nil, names.sourceCapped)
			}
			matches, err := names.match(ctx, "One-Step", "catalog")
			if tc.wantTooLarge {
				if !errors.Is(err, ErrProductNamesTooLarge) || len(matches) != 0 {
					t.Fatalf("names=%v error=%v, want names cap error", matches, err)
				}
			} else if err != nil || len(matches) != 1 || matches[0].Span != "one step" ||
				matches[0].Total != 2 || !reflect.DeepEqual(matches[0].Products, before) {
				t.Fatalf("names=%v error=%v, want one step with both products", matches, err)
			}
			firstBuild := names.done
			again, againErr := names.match(ctx, "One-Step", "catalog")
			if firstBuild == nil || names.done != firstBuild || !reflect.DeepEqual(matches, again) || !errors.Is(againErr, err) {
				t.Fatalf("second lookup: names=%v error=%v, want the same build and result", again, againErr)
			}
			after, err := index.searchProducts(ctx, words, "catalog", 2)
			if err != nil || !reflect.DeepEqual(after, before) {
				t.Fatalf("search changed: before=%v after=%v error=%v", before, after, err)
			}
		})
	}

	t.Run("search and display may both be capped", func(t *testing.T) {
		names := &productNameIndex{maxRows: maxProductNameRows, maxBytes: maxProductNameBytes}
		index := &ProductLinkIndex{names: names, searchOff: true, productsOff: true}
		names.add(Product{ID: "a", Domain: "catalog", Title: "One-Step"})
		hits, err := index.names.match(t.Context(), "One-Step", "catalog")
		if err != nil || len(hits) != 1 || hits[0].Total != 1 {
			t.Fatalf("names=%v error=%v, want one step", hits, err)
		}
	})
}

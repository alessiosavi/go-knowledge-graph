package graph

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/neo4j/neo4j-go-driver/v6/neo4j"

	"github.com/alessiosavi/go-knowledge-graph/internal/graph/graphtest/namecontract"
)

func TestProductNameSnapshotContract(t *testing.T) {
	const domain = "catalog"
	rows, cases := namecontract.Catalogue("snapshot", domain, "other")
	index := &ProductLinkIndex{}
	budget := productLinkBudget{maxRows: len(rows)}
	for _, row := range rows {
		index.addProductSearchRow(Product{ID: row.ID, ProductID: row.ProductID, Store: row.Store, Domain: row.Domain, Title: row.Title}, &budget)
	}
	for _, tc := range cases {
		t.Run(tc.Name, func(t *testing.T) {
			got, err := index.matchProductNames(t.Context(), tc.Question, domain, maxProductNameRows, maxProductNameBytes)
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
		name         string
		rows, bytes  int
		wantTooLarge bool
	}{
		{"fits", maxProductNameRows, maxProductNameBytes, false},
		{"row overflow", 1, maxProductNameBytes, true},
		{"rank byte overflow", maxProductNameRows, 1, true},
		{"prefix byte overflow", maxProductNameRows, 200, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			index := &ProductLinkIndex{}
			budget := productLinkBudget{maxRows: 2}
			for _, p := range []Product{
				{ID: "a", Domain: "catalog", Title: "One-Step"},
				{ID: "b", Domain: "catalog", Title: "One-Step Extra"},
			} {
				index.addProductSearchRow(p, &budget)
			}
			words := []string{"one", "step"}
			before, err := index.searchProducts(ctx, words, "catalog", 2)
			if err != nil || len(before) != 2 || index.names.done != nil {
				t.Fatalf("before names lookup: hits=%v error=%v built=%t", before, err, index.names.done != nil)
			}
			matches, err := index.matchProductNames(ctx, "One-Step", "catalog", tc.rows, tc.bytes)
			if tc.wantTooLarge {
				if !errors.Is(err, ErrProductNamesTooLarge) || len(matches) != 0 {
					t.Fatalf("names=%v error=%v, want names cap error", matches, err)
				}
			} else if err != nil || len(matches) != 1 || matches[0].Span != "one step" ||
				matches[0].Total != 2 || !reflect.DeepEqual(matches[0].Products, before) {
				t.Fatalf("names=%v error=%v, want one step with both products", matches, err)
			}
			firstBuild := index.names.done
			again, againErr := index.matchProductNames(ctx, "One-Step", "catalog", tc.rows, tc.bytes)
			if firstBuild == nil || index.names.done != firstBuild || !reflect.DeepEqual(matches, again) || !errors.Is(againErr, err) {
				t.Fatalf("second lookup: names=%v error=%v, want the same build and result", again, againErr)
			}
			after, err := index.searchProducts(ctx, words, "catalog", 2)
			if err != nil || !reflect.DeepEqual(after, before) {
				t.Fatalf("search changed: before=%v after=%v error=%v", before, after, err)
			}
		})
	}

}

func TestProductNamesCandidateCap(t *testing.T) {
	const total = 40
	index := &ProductLinkIndex{}
	budget := productLinkBudget{maxRows: total}
	for i := total - 1; i >= 0; i-- {
		index.addProductSearchRow(Product{
			Domain: "catalog", Store: "shop.example", ProductID: fmt.Sprintf("shop.example:%02d", i), Title: "Lamp Pro",
		}, &budget)
	}
	matches, err := index.matchProductNames(t.Context(), "Lamp Pro", "catalog", maxProductNameRows, maxProductNameBytes)
	if err != nil || len(matches) != 1 || matches[0].Total != total || len(matches[0].Products) != 32 {
		t.Fatalf("names=%v error=%v, want %d total and 32 candidates", matches, err, total)
	}
	for i, product := range matches[0].Products {
		if want := fmt.Sprintf("shop.example:%02d", i); product.ProductID != want {
			t.Errorf("candidate %d = %q, want %q", i, product.ProductID, want)
		}
	}
}

func TestProductLinkSnapshotDefersNames(t *testing.T) {
	for _, tc := range []struct {
		name        string
		maxRows     int
		wantVisited int
		wantCapped  bool
	}{
		{"warm snapshot", maxProductLinkRows, 3, false},
		{"all legs capped", 1, 2, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rows := &nameSnapshotRows{}
			for i := range 3 {
				id := fmt.Sprint(i)
				rows.records = append(rows.records, &neo4j.Record{
					Keys:   []string{"id", "product_id", "store", "domain", "store_domain", "title", "link"},
					Values: []any{id, "shop.example:" + id, "shop.example", "stale", "catalog", "Lamp Pro", "https://shop.example/products/lamp-pro-" + id},
				})
			}
			store := &Store{driver: nameSnapshotDriver{rows: rows}}
			snapshot, err := store.buildProductLinkSnapshotWithLimit(t.Context(), maxProductMentionValues, tc.maxRows)
			if err != nil {
				t.Fatal(err)
			}
			index := snapshot.index
			if !reflect.ValueOf(&index.names).Elem().IsZero() {
				t.Error("snapshot retains name state before the first lookup")
			}
			if rows.visited != tc.wantVisited || rows.consumed != tc.wantCapped ||
				index.urlOff != tc.wantCapped || index.pageOff != tc.wantCapped ||
				index.productsOff != tc.wantCapped || index.searchOff != tc.wantCapped {
				t.Errorf("visited=%d consumed=%t urlOff=%t pageOff=%t productsOff=%t searchOff=%t",
					rows.visited, rows.consumed, index.urlOff, index.pageOff, index.productsOff, index.searchOff)
			}
			store.productLinks.snapshot = snapshot
			matches, err := store.MatchProductNames(t.Context(), "Lamp Pro", "catalog")
			if tc.wantCapped {
				if !errors.Is(err, ErrProductLinkSearchTooLarge) || len(matches) != 0 || index.names.done != nil {
					t.Fatalf("capped names=%v error=%v, want search cap error without a build", matches, err)
				}
			} else if err != nil || len(matches) != 1 || matches[0].Total != 3 || matches[0].Products[0].Domain != "catalog" {
				t.Fatalf("names=%v error=%v, want all three products in the store's bound domain", matches, err)
			}
		})
	}
}

type nameSnapshotDriver struct {
	neo4j.Driver
	rows *nameSnapshotRows
}

func (d nameSnapshotDriver) NewSession(context.Context, neo4j.SessionConfig) neo4j.Session {
	return nameSnapshotSession{rows: d.rows}
}

type nameSnapshotSession struct {
	neo4j.Session
	rows *nameSnapshotRows
}

func (s nameSnapshotSession) BeginTransaction(context.Context, ...func(*neo4j.TransactionConfig)) (neo4j.ExplicitTransaction, error) {
	return nameSnapshotTx{rows: s.rows}, nil
}

func (nameSnapshotSession) Close(context.Context) error { return nil }

type nameSnapshotTx struct {
	neo4j.ExplicitTransaction
	rows *nameSnapshotRows
}

func (tx nameSnapshotTx) Run(_ context.Context, query string, _ map[string]any) (neo4j.Result, error) {
	switch {
	case strings.Contains(query, "RETURN p.id AS owner,v.title AS label"):
		return &nameSnapshotRows{}, nil
	case query == allProductLinksQuery:
		return tx.rows, nil
	case strings.HasPrefix(query, productStoresMatch):
		return &nameSnapshotRows{records: []*neo4j.Record{{
			Keys: []string{"store", "domain"}, Values: []any{"shop.example", "catalog"},
		}}}, nil
	default:
		return nil, fmt.Errorf("unexpected snapshot query: %q", query)
	}
}

func (nameSnapshotTx) Commit(context.Context) error { return nil }
func (nameSnapshotTx) Close(context.Context) error  { return nil }

type nameSnapshotRows struct {
	neo4j.Result
	records  []*neo4j.Record
	visited  int
	consumed bool
}

func (r *nameSnapshotRows) Next(context.Context) bool {
	if r.visited == len(r.records) {
		return false
	}
	r.visited++
	return true
}

func (r *nameSnapshotRows) Record() *neo4j.Record { return r.records[r.visited-1] }
func (*nameSnapshotRows) Err() error              { return nil }
func (r *nameSnapshotRows) Collect(context.Context) ([]*neo4j.Record, error) {
	return r.records, nil
}
func (r *nameSnapshotRows) Consume(context.Context) (neo4j.ResultSummary, error) {
	r.consumed = true
	return nil, nil
}

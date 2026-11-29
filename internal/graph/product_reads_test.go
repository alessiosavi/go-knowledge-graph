package graph

import (
	"errors"
	"testing"

	"github.com/alessiosavi/go-knowledge-graph/internal/productobs"
)

func TestResolveProductLookup(t *testing.T) {
	const (
		graphID    = "0123456789abcdef0123456789abcdef"
		store      = "shop.example"
		prefixedID = "shop.example:1234"
	)
	tests := []struct {
		name          string
		lookup        ProductLookup
		wantStore     string
		wantProductID string
		wantErr       error
	}{
		{name: "graph ID", lookup: ProductLookup{ID: graphID}},
		{name: "prefixed product ID", lookup: ProductLookup{ProductID: prefixedID}, wantStore: store, wantProductID: prefixedID},
		{name: "store and bare suffix", lookup: ProductLookup{Store: store, ProductID: "1234"}, wantStore: store, wantProductID: prefixedID},
		{name: "store and full ID", lookup: ProductLookup{Store: store, ProductID: prefixedID}, wantStore: store, wantProductID: prefixedID},
		{
			name:          "store and other prefix",
			lookup:        ProductLookup{Store: store, ProductID: "other.example:1234"},
			wantStore:     store,
			wantProductID: "shop.example:other.example:1234",
		},
		{name: "source ID in graph ID field", lookup: ProductLookup{ID: prefixedID}, wantStore: store, wantProductID: prefixedID},
		{
			name:          "suffix with a colon",
			lookup:        ProductLookup{ProductID: "shop.example:prefix:tail"},
			wantStore:     store,
			wantProductID: "shop.example:prefix:tail",
		},
		{
			name:          "store and bare GID",
			lookup:        ProductLookup{Store: store, ProductID: "gid://shopify/Product/1"},
			wantStore:     store,
			wantProductID: "shop.example:gid://shopify/Product/1",
		},
		{name: "empty suffix", lookup: ProductLookup{ProductID: "shop.example:"}, wantStore: store, wantProductID: "shop.example:"},
		{name: "invalid prefix", lookup: ProductLookup{ProductID: "Bad_Store:1234"}, wantErr: ErrProductReadInput},
		{name: "bare suffix without a store", lookup: ProductLookup{ProductID: "1234"}, wantErr: ErrProductReadInput},
		{name: "mixed ID and product ID", lookup: ProductLookup{ID: graphID, ProductID: prefixedID}, wantErr: ErrProductReadInput},
		{name: "mixed ID and store", lookup: ProductLookup{ID: prefixedID, Store: store}, wantErr: ErrProductReadInput},
		{name: "store only", lookup: ProductLookup{Store: store}, wantErr: ErrProductReadInput},
		{name: "empty lookup", wantErr: ErrProductReadInput},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			id, store, productID, err := resolveProductLookup(tc.lookup)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("resolveProductLookup(%+v) error = %v, want %v", tc.lookup, err, tc.wantErr)
			}
			if tc.wantErr != nil {
				return
			}
			wantID := graphID
			if tc.wantStore != "" {
				wantID = productobs.ProductID(tc.wantStore, tc.wantProductID)
			}
			if id != wantID || store != tc.wantStore || productID != tc.wantProductID {
				t.Errorf("resolveProductLookup(%+v) = (%q, %q, %q), want (%q, %q, %q)", tc.lookup,
					id, store, productID, wantID, tc.wantStore, tc.wantProductID)
			}
		})
	}
}

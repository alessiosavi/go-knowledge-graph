package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/alessiosavi/go-knowledge-graph/internal/config"
	"github.com/alessiosavi/go-knowledge-graph/internal/graph/graphtest"
	"github.com/alessiosavi/go-knowledge-graph/internal/productobs"
)

func TestProductVariantLookupR4cREST(t *testing.T) {
	st := graphtest.ProductVariantSnapshot(t)
	h := NewServer(config.Config{}, st, nil).Handler()
	const path = "/v1/products"
	for _, tc := range []struct{ suffix, selected string }{
		{"/" + productobs.ProductID(graphtest.VariantStore, graphtest.VariantMember), graphtest.VariantMember},
		{"?product_id=" + url.QueryEscape(graphtest.VariantMember), graphtest.VariantMember},
		{"?store=" + graphtest.VariantStore + "&product_id=member", graphtest.VariantMember},
		{"?product_id=" + url.QueryEscape(graphtest.VariantOwner), ""},
	} {
		rr := do(t, h, http.MethodGet, path+tc.suffix, nil, nil)
		var out struct {
			ProductID string `json:"product_id"`
			Selected  string `json:"selected_variant"`
			Variants  []struct {
				ProductID string `json:"product_id"`
				Title     string `json:"title"`
				Option    string `json:"option"`
				SKU       string `json:"sku"`
			} `json:"variants"`
		}
		err := json.Unmarshal(rr.Body.Bytes(), &out)
		if rr.Code != 200 || err != nil || out.ProductID != graphtest.VariantOwner || out.Selected != tc.selected ||
			len(out.Variants) != 1 || out.Variants[0].ProductID != graphtest.VariantMember || out.Variants[0].Title != "Size small" ||
			out.Variants[0].Option != "Small" || out.Variants[0].SKU != "KIT-S" || (tc.selected == "" && strings.Contains(rr.Body.String(), `"selected_variant"`)) {
			t.Errorf("GET %s: %d %s (%v)", tc.suffix, rr.Code, rr.Body, err)
		}
	}
	if rr := do(t, h, http.MethodGet, path+"?store="+graphtest.VariantStore+"&product_id=missing", nil, nil); rr.Code != 404 {
		t.Errorf("missing ID: %d %s", rr.Code, rr.Body)
	}
}

func TestProductVariantRefusalsR3REST(t *testing.T) {
	st := graphtest.ProductVariantSnapshot(t)
	h := NewServer(config.Config{}, st, nil).Handler()
	put := func(record string, code int, status string) {
		t.Helper()
		rr := doJSON(t, h, http.MethodPut, "/v1/products", fmt.Sprintf(`{"seq":2,"record":%s}`, record))
		assertProductMutationError(t, rr, code, status, nil)
	}
	base, _, _ := strings.Cut(graphtest.VariantRecord, `,"variants"`)
	put(graphtest.VariantRecord, 400, "invalid_record")
	put(base+"}", 409, "variant_conflict")
	put(strings.Replace(base, graphtest.VariantOwner, graphtest.VariantMember, 1)+"}", 409, "variant_conflict")
}

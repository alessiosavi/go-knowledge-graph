package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"

	"github.com/alessiosavi/go-knowledge-graph/internal/config"
	"github.com/alessiosavi/go-knowledge-graph/internal/graph"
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
	put := func(seq int, record string) *httptest.ResponseRecorder {
		t.Helper()
		return doJSON(t, h, http.MethodPut, "/v1/products", fmt.Sprintf(`{"seq":%d,"record":%s}`, seq, record))
	}
	applied := func(seq int, record, status string) {
		t.Helper()
		rr := put(seq, record)
		var out graph.ProductMutationResult
		if err := json.Unmarshal(rr.Body.Bytes(), &out); rr.Code != 200 || err != nil || out.Status != status || out.SeenSeq != int64(seq) {
			t.Fatalf("PUT at %d: %d %s (%v), want %s", seq, rr.Code, rr.Body, err, status)
		}
	}
	base, variant, _ := strings.Cut(graphtest.VariantRecord, `,"variants"`)
	otherID := graphtest.VariantStore + ":other"
	other := strings.Replace(base, graphtest.VariantOwner, otherID, 1)
	alias := strings.Replace(base, graphtest.VariantOwner, graphtest.VariantMember, 1)
	replacement := strings.Replace(graphtest.VariantRecord, "KIT-S", "KIT-NEW", 1)
	applied(2, replacement, "updated")
	applied(3, other+"}", "created")

	get := func(id string, code int) string {
		t.Helper()
		rr := do(t, h, http.MethodGet, "/v1/products?product_id="+url.QueryEscape(id), nil, nil)
		if rr.Code != code {
			t.Fatalf("GET %s = %d %s, want %d", id, rr.Code, rr.Body, code)
		}
		return rr.Body.String()
	}
	storeState := func() graph.ProductStores {
		t.Helper()
		state, err := st.ListProductStores(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		return state
	}
	before := storeState()
	ownerBefore, otherBefore := get(graphtest.VariantMember, 200), get(otherID, 200)
	if !strings.Contains(ownerBefore, "KIT-NEW") {
		t.Fatalf("replacement lookup = %s", ownerBefore)
	}
	for _, record := range []string{
		alias + "}",
		base + `,"variants"` + strings.Replace(variant, graphtest.VariantMember, otherID, 1),
		other + `,"variants"` + variant,
		base + "}",
	} {
		assertProductMutationError(t, put(4, record), 409, "variant_conflict", nil)
		if !reflect.DeepEqual(storeState(), before) || get(graphtest.VariantMember, 200) != ownerBefore || get(otherID, 200) != otherBefore {
			t.Fatal("refusal changed the store or product lookups")
		}
	}
	assertProductMutationError(t, put(4, base+`,"variants":null}`), 400, "invalid_request", nil)
	applied(4, base+`,"variants":[]}`, "updated")
	get(graphtest.VariantMember, 404)
	applied(5, other+`,"variants"`+variant, "updated")
	if got := get(graphtest.VariantMember, 200); !strings.Contains(got, `"product_id":"`+otherID+`"`) {
		t.Fatalf("regrouped variant lookup = %s", got)
	}
}

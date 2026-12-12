package mcp

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/alessiosavi/go-knowledge-graph/internal/config"
	"github.com/alessiosavi/go-knowledge-graph/internal/graph"
	"github.com/alessiosavi/go-knowledge-graph/internal/graph/graphtest"
	"github.com/alessiosavi/go-knowledge-graph/internal/search"
)

func TestFindProductsQueryToolArguments(t *testing.T) {
	s := NewServer(config.Config{}, &graph.Store{}, nil)
	session := connectServer(t, s)
	for field, value := range map[string]any{
		"feature": "code", "value": "ceramic", "min": "1", "max": "5", "cursor": "previous",
		"limit": 21, "domain": "Bad!", "query": strings.Repeat("é", 501),
	} {
		args := map[string]any{"query": "ceramic"}
		args[field] = value
		result := callTool(t, session, "find_products", args)
		wire, err := json.Marshal(result.Content)
		if err != nil || !result.IsError || !strings.Contains(string(wire), field) {
			t.Errorf("%s: %+v %s %v", field, result, wire, err)
		}
	}
	for _, limit := range []any{0, -1, 1.5, "10"} {
		result := callTool(t, session, "find_products", map[string]any{"query": "ceramic", "limit": limit})
		wire, err := json.Marshal(result.Content)
		if err != nil || !result.IsError || !strings.Contains(string(wire), "limit") {
			t.Errorf("limit %v: %+v %s %v", limit, result, wire, err)
		}
	}
	result := callTool(t, session, "find_products", map[string]any{
		"query": "ceramic", "feature": "", "value": "", "min": nil, "max": "", "cursor": nil,
	})
	wire, err := json.Marshal(result.StructuredContent)
	if err != nil || result.IsError || !strings.Contains(string(wire), `"meaning_status":"disabled"`) {
		t.Fatalf("disabled response: %+v %s %v", result, wire, err)
	}
	for _, query := range []any{nil, "  "} {
		result := callTool(t, session, "find_products", map[string]any{
			"query": query, "limit": 51, "feature": "code", "value": "1",
		})
		wire, err := json.Marshal(result.Content)
		if err != nil || !result.IsError || !strings.Contains(string(wire), "50") {
			t.Errorf("expected feature limit for %v: %+v %s %v", query, result, wire, err)
		}
	}
}

func TestFindProductsIntegerLimit(t *testing.T) {
	session := connectInMemory(t, config.Config{}, &graph.Store{}, nil)
	for _, tc := range []struct {
		mode      string
		args      map[string]any
		wantError string
	}{
		{mode: "query", args: map[string]any{"query": "ceramic"}},
		{
			mode: "feature",
			// Cursor validation follows limit validation and needs no database.
			args:      map[string]any{"feature": "length", "value": "20 mm", "cursor": "invalid"},
			wantError: "malformed cursor",
		},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			tc.args["limit"] = json.Number("1e1")
			result := callTool(t, session, "find_products", tc.args)
			if got := toolErrorText(result); !result.IsError || !strings.Contains(got, "cannot unmarshal number 1e1") || !strings.Contains(got, "limit") {
				t.Errorf("limit 1e1: want a limit decoding error, got %q", got)
			}

			tc.args["limit"] = 10
			result = callTool(t, session, "find_products", tc.args)
			if tc.wantError != "" {
				if got := toolErrorText(result); !result.IsError || !strings.Contains(got, tc.wantError) {
					t.Fatalf("limit 10: want %q after limit validation, got %q", tc.wantError, got)
				}
				return
			}
			if got := structured[search.ProductQueryResult](t, result); got.MeaningStatus != "disabled" {
				t.Fatalf("limit 10: want disabled query response, got %+v", got)
			}
		})
	}
}

func TestProductTextReadMCP(t *testing.T) {
	st := graphtest.ProductTextReads(t)
	cfg := config.Config{ProductText: config.ProductTextConfig{Search: true}}
	s := NewServer(cfg, st, nil)
	s.SetEmbedder(graphtest.ProductTextEmbedder{})
	session := connectServer(t, s)
	names := callTool(t, session, "find_products", map[string]any{"name": "Ceramickit", "domain": graphtest.TextReadDomain})
	data, nameErr := json.Marshal(names.StructuredContent)
	var discovery search.ProductNameResult
	if nameErr != nil || names.IsError || json.Unmarshal(data, &discovery) != nil || discovery.Mode != "name" || len(discovery.Hits) != 1 || discovery.Hits[0].Product.ID != graphtest.TextReadManyID {
		t.Fatalf("name: %+v %s", names, data)
	}
	r := callTool(t, session, "find_products", map[string]any{"query": "ceramic", "domain": graphtest.TextReadDomain})
	wire, err := json.Marshal(r.StructuredContent)
	var query search.ProductQueryResult
	if err != nil || r.IsError || json.Unmarshal(wire, &query) != nil || query.MeaningStatus != "partial" ||
		len(query.Hits) != 1 || len(query.Hits[0].Matched) != 1 || query.Hits[0].Matched[0].Key != "key-1" {
		t.Fatalf("query: %+v %s (%v)", r, wire, err)
	}
	for _, tc := range []struct {
		id             string
		keys           []string
		texts, omitted int
	}{
		{graphtest.TextReadManyID, nil, 64, 6},
		{graphtest.TextReadManyID, []string{"key-1", "missing"}, 1, 0},
		{graphtest.TextReadLargeID, nil, 2, 20},
	} {
		args := map[string]any{"id": tc.id, "with_texts": true}
		if tc.keys != nil {
			args["text_keys"] = tc.keys
		}
		r := callTool(t, session, "get_product", args)
		wire, err := json.Marshal(r.StructuredContent)
		var out graph.ProductDetail
		if err != nil || r.IsError || json.Unmarshal(wire, &out) != nil ||
			out.ProductTextFields == nil || len(out.Texts) != tc.texts || out.TextsOmitted != tc.omitted {
			t.Fatalf("lookup %v: %+v (encoded %d bytes, %v)", args, r, len(wire), err)
		}
	}
}

func TestProductVariantLookupR4cMCP(t *testing.T) {
	st := graphtest.ProductVariantSnapshot(t)
	session := connectServer(t, NewServer(config.Config{}, st, nil))
	for _, tc := range []struct{ id, selected string }{
		{graphtest.VariantMember, graphtest.VariantMember},
		{graphtest.VariantOwner, ""},
	} {
		r := callTool(t, session, "get_product", map[string]any{"product_id": tc.id})
		wire, err := json.Marshal(r.StructuredContent)
		var out struct {
			ProductID string `json:"product_id"`
			Selected  string `json:"selected_variant"`
			Variants  []struct {
				ProductID string `json:"product_id"`
			} `json:"variants"`
		}
		if err != nil || r.IsError || json.Unmarshal(wire, &out) != nil || out.ProductID != graphtest.VariantOwner ||
			out.Selected != tc.selected || len(out.Variants) != 1 || out.Variants[0].ProductID != graphtest.VariantMember {
			t.Errorf("get_product %s: %+v %s (%v)", tc.id, r, wire, err)
		}
	}
}

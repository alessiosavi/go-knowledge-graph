package agent

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/alessiosavi/go-knowledge-graph/internal/chunkread"
	"github.com/alessiosavi/go-knowledge-graph/internal/graph"
)

type discoveryStore struct{ productSearchToolStore }

func (*discoveryStore) DiscoverProducts(ctx context.Context, q, domain string, limit int) (graph.ProductDiscovery, error) {
	p := graph.Product{ID: "00112233445566778899aabbccddeeff", ProductID: "shop.com:2", Title: "Sto-Ne", Domain: domain, Store: "shop.com"}
	return graph.ProductDiscovery{Base: []graph.ProductSuggestion{{Product: graph.Product{ID: "other", ProductID: "shop.com:1", Domain: domain}, Match: "title"}}, Names: []graph.ProductSuggestion{{Product: p, Match: "separator", Span: "stone", Ambiguous: true}}}, nil
}

func TestNameEvidenceJourney(t *testing.T) {
	if !strings.Contains(toolDefs(true)[0].Function.Description, "name_reason") || strings.Contains(toolDefs(false)[0].Function.Description, "name_reason") {
		t.Fatal("discovery tool descriptions")
	}
	server := Server{store: &discoveryStore{}}
	server.cfg.Discovery.WordLists = "fixture"
	ctx := withDomain(t.Context(), "shop")
	result, err := server.toolSearch(ctx, json.RawMessage(`{"query":"stone","kind":"product","limit":3}`))
	if err != nil {
		t.Fatal(err)
	}
	o := result.(searchOut)
	if len(o.Hits) != 2 || o.Hits[0].ID != "other" || !o.Hits[1].Ambiguous || o.NameGuidance == "" {
		t.Fatal(o)
	}
	s := newSeenIndex()
	s.observedProducts = map[string]struct{}{}
	s.question = []string{"stone"}
	s.addProduct("00112233445566778899aabbccddeeff", "shop.com:2")
	s.record("search", o)
	check := func(want bool) {
		t.Helper()
		for _, token := range []string{"00112233445566778899aabbccddeeff", "shop.com:2", "label:00112233445566778899aabbccddeeff"} {
			m := resolveResponseMarks("[["+token+"]]", s, 5)
			if (len(m.Products) > 0) != want {
				t.Fatalf("%s: %+v", token, m)
			}
		}
		if _, ok := s.observedProducts["shop.com:2"]; ok != want {
			t.Fatal("incorrect replay evidence")
		}
	}
	check(false)
	var opened productDetailOut
	opened.Product = graph.Product{ID: "00112233445566778899aabbccddeeff", ProductID: "shop.com:2", Brand: "Quartz"}
	s.record("get_product", opened)
	check(false)
	s.record("search", searchOut{Hits: []searchHitOut{{Kind: "product", Match: "meaning", ID: "00112233445566778899aabbccddeeff", ProductID: "shop.com:2"}}})
	check(false)
	links := []chunkread.ChunkProduct{{ID: "00112233445566778899aabbccddeeff", ProductID: "shop.com:2", Via: []string{"code"}, OutsideReturnedText: true}}
	chunks := chunkread.Result{Chunks: []chunkread.Item{{ID: "passage", Products: &links}}}
	s.record("get_chunks", chunks)
	check(false)
	links[0].OutsideReturnedText = false
	s.record("get_chunks", chunks)
	check(true)
	s = newSeenIndex()
	s.observedProducts = map[string]struct{}{}
	s.question = []string{"quartz", "stone"}
	s.record("search", o)
	check(false)
	s.record("get_product", opened)
	check(true)
}

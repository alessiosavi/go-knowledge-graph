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

	ctx := server.evidenceContext(withDomain(t.Context(), "shop"), "stone", nil)
	result, err := server.toolSearch(ctx, json.RawMessage(`{"query":"stone","kind":"product","limit":3}`))
	if err != nil {
		t.Fatal(err)
	}
	o := result.(searchOut)
	if len(o.Hits) != 1 || o.Hits[0].ID != "other" || len(o.Suggestions) != 1 || !o.Suggestions[0].Ambiguous || o.NameGuidance == "" {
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

func TestNameEvidenceOrder(t *testing.T) {
	const productID = "shop.com:2"
	const variantID = "shop.com:3"
	var opened productDetailOut
	opened.Product = graph.Product{ID: "owner", Store: "shop.com", ProductID: productID}
	opened.Variants = []graph.ProductVariant{{ProductID: variantID}}
	opened.ProductTextFields = &graph.ProductTextFields{Texts: []graph.ProductText{{Key: "material", Text: "stone"}}}
	opened.Pages = []graph.ProductPage{{ChunkIDs: []string{"page"}}}
	opened.ProductMentionFields = &graph.ProductMentionFields{Mentions: []graph.ProductChunkMention{{ChunkID: "mention", DocID: "doc", Excerpt: "sample"}}}
	links := []chunkread.ChunkProduct{{ID: "owner", ProductID: productID, Via: []string{"code"}}}
	chunks := chunkread.Result{Chunks: []chunkread.Item{{ID: "code", Products: &links}}}
	for _, order := range []string{"open first", "code first"} {
		t.Run(order, func(t *testing.T) {
			s := newSeenIndex()
			s.question = []string{"stone"}
			s.record("search", searchOut{Hits: []searchHitOut{{Kind: "product", Match: "name", ProductID: productID, Ambiguous: true, NameSpan: "stone"}}})
			open := func() { s.record("get_product", opened) }
			code := func() { s.record("get_chunks", chunks) }
			first, second := open, code
			if order == "code first" {
				first, second = second, first
			}
			first()
			for _, id := range []string{productID, variantID, "owner"} {
				if _, ok := s.Product(id); ok {
					t.Fatalf("early citation for %s", id)
				}
			}
			if s.Chunk("mention") {
				t.Fatal("unconfirmed product supplied its own mention")
			}
			second()
			for _, id := range []string{productID, variantID, "owner"} {
				if got, ok := s.Product(id); !ok || got != productID {
					t.Errorf("unavailable %s", id)
				}
			}
			card := buildAnswerCard(graph.ProductCard{Product: opened.Product}, s)
			if len(card.Texts) != 1 || card.Texts[0].Tool != "get_product" || !s.Chunk("mention") {
				t.Errorf("missing detail: %+v", card.Texts)
			}
			for _, id := range []string{"page", "mention", "code"} {
				if got := s.Links(id); len(got) != 1 || got[0].ProductID != productID {
					t.Errorf("link %q: %+v", id, got)
				}
			}
		})
	}
}

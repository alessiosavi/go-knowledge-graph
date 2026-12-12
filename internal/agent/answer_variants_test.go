package agent

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/alessiosavi/go-knowledge-graph/internal/chunkread"
	"github.com/alessiosavi/go-knowledge-graph/internal/config"
	"github.com/alessiosavi/go-knowledge-graph/internal/extract"
	"github.com/alessiosavi/go-knowledge-graph/internal/graph"
	"github.com/alessiosavi/go-knowledge-graph/internal/graph/graphtest"
	"github.com/alessiosavi/go-knowledge-graph/internal/ingest"
)

func TestVariantManualAnswerE1(t *testing.T) {
	st := graphtest.ProductVariantSnapshot(t)
	ctx := t.Context()
	const passage = "Tighten the implant kit to 15 Ncm."
	cfg := config.Config{Ingest: config.IngestConfig{
		SpoolDir: t.TempDir(), SpoolMaxCount: 4, SpoolMaxBytes: 1 << 20,
		ChunkWords: 120, MaxChunks: 8, ChunkDedup: "off",
	}}
	pipe := ingest.NewPipeline(cfg, st, &extract.Mock{}, nil, ingest.DefaultLoader(nil, nil))
	pipe.SetWriteMode(ingest.WriteMode{Domains: true})
	manual, err := pipe.Submit(ctx, ingest.Input{
		Source: "variant-manual", Title: "Implant manual", Text: passage,
		Products: []string{graphtest.VariantMember},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := st.DeleteDocument(context.Background(), manual.DocumentID); err != nil {
			t.Error(err)
		}
	})
	if err := pipe.Process(ctx, manual.DocumentID); err != nil {
		t.Fatal(err)
	}
	chunkID := graph.ChunkID(manual.DocumentID, 0)
	chunks, err := chunkread.Read(ctx, st, chunkread.Request{
		IDs: []string{chunkID}, Scope: graph.Exact(graphtest.VariantDomain), WithProducts: true,
		ProductStores: []string{graphtest.VariantStore},
	})
	if err != nil || chunks.ProductsError != "" || len(chunks.Chunks) != 1 || chunks.Chunks[0].Products == nil {
		t.Fatalf("read manual: %+v, %v", chunks, err)
	}
	links := *chunks.Chunks[0].Products
	if len(links) != 1 || links[0].ProductID != graphtest.VariantOwner || !slices.Equal(links[0].Via, []string{"ref"}) {
		t.Fatalf("chunk products = %+v, want owner via ref", links)
	}
	s := scriptedVariantAnswer(t, st,
		toolCallReply("manual", "get_chunks", answerJSON(t, map[string]any{"ids": []string{chunkID}, "with_products": true})),
		contentReply("Tighten to 15 Ncm [["+graphtest.VariantOwner+"]] [["+chunkID+"]]."),
	)
	out := variantAnswer(t, s, responseFixtureRequest{Domain: graphtest.VariantDomain, Input: "How tightly should I fasten it?"})
	if len(out.Products) != 1 || out.Products[0].ProductID != graphtest.VariantOwner ||
		!slices.Equal(out.Products[0].PassageIDs, []string{chunkID}) || out.Dropped.NotFound != 0 || len(out.Passages) != 1 {
		t.Fatalf("answer = %+v", out)
	}
	cited := out.Passages[0]
	if cited.DocumentID != manual.DocumentID || len(cited.Excerpts) != 1 || cited.Excerpts[0].Text != passage ||
		len(cited.Links) != 1 || cited.Links[0].ProductID != graphtest.VariantOwner || !slices.Equal(cited.Links[0].Via, []string{"ref"}) {
		t.Fatalf("passage = %+v", cited)
	}
}

func scriptedVariantAnswer(t *testing.T, st *graph.Store, replies ...stubResponse) *Server {
	t.Helper()
	cfg := enabledCfg("https://variant-fixture.invalid")
	cfg.Agent.AnswerEnabled = true
	s := NewServer(cfg, st, nil)
	s.llm.http.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) {
		if len(replies) == 0 {
			t.Fatal("unexpected model request")
		}
		reply := replies[0]
		replies = replies[1:]
		return &http.Response{StatusCode: reply.status, Body: io.NopCloser(strings.NewReader(reply.body))}, nil
	})
	return s
}

func variantAnswer(t *testing.T, s *Server, req responseFixtureRequest) fullResponseResult {
	t.Helper()
	rr := postResponse(s, strings.TrimSuffix(answerJSON(t, req), "}")+`,"store":false,"include":["all"]}`)
	expectAnswerHTTP(t, rr, http.StatusOK, "", "")
	var out fullResponseResult
	if err := json.Unmarshal(rr.Body.Bytes(), &out); err != nil || out.Status != "completed" {
		t.Fatalf("answer: %s (%v)", rr.Body, err)
	}
	return out
}

func TestVariantAnswerContextR5(t *testing.T) {
	st := graphtest.ProductVariantSnapshot(t)
	s := scriptedVariantAnswer(t, st,
		toolCallReply("pick", "get_product", answerJSON(t, map[string]any{"product_id": graphtest.VariantMember, "with_mentions": false})),
		contentReply("Use the implant kit [["+graphtest.VariantMember+"]] [["+graphtest.VariantOwner+"]]."),
	)
	out := variantAnswer(t, s, responseFixtureRequest{Domain: graphtest.VariantDomain, Input: "What is this item?",
		Context: &AnswerContext{ProductIDs: []string{graphtest.VariantMember}}})
	if len(out.Products) != 1 || out.Products[0].ProductID != graphtest.VariantOwner || out.Dropped == nil || *out.Dropped != (answerDropped{}) {
		t.Fatalf("answer = %+v", out)
	}
}

func TestVariantProductBudgetR5(t *testing.T) {
	selected := "kit.test:" + strings.Repeat("<", 1024-len("kit.test:"))
	long := strings.Repeat("<", 1024)
	for _, tc := range []struct {
		name          string
		brandSize     int
		wantSelection string
	}{
		{"drop_variants_first", 0, selected},
		{"also_drop_selected_id", 1050, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			detailMap := map[string]any{
				"id": "owner-graph-id", "store": "kit.test", "product_id": "kit.test:root", "title": strings.Repeat("<", 4096),
				"brand": strings.Repeat("<", tc.brandSize), "features": []any{},
				"pages":            []map[string]any{{"id": "manual", "source": "manual.txt", "chunk_ids": []string{"passage"}}},
				"variants":         []map[string]string{{"product_id": selected, "title": long, "option": long, "sku": long, "link": long}},
				"selected_variant": selected,
			}
			var detail graph.ProductDetailWithMentions
			if err := json.Unmarshal([]byte(answerJSON(t, detailMap)), &detail); err != nil {
				t.Fatal(err)
			}
			s := &Server{store: agentMentionStore{detail: detail}}
			result, err := s.toolGetProduct(t.Context(), json.RawMessage(`{"id":"owner-graph-id","with_mentions":false}`))
			wire := answerJSON(t, result)
			var out struct {
				Selected  string              `json:"selected_variant"`
				Variants  []json.RawMessage   `json:"variants"`
				Truncated int                 `json:"variants_truncated"`
				Pages     []graph.ProductPage `json:"pages"`
			}
			if err != nil || json.Unmarshal([]byte(wire), &out) != nil || len(wire) > agentResultBudget ||
				out.Truncated != 1 || len(out.Variants) != 0 || out.Selected != tc.wantSelection ||
				len(out.Pages) != 1 || !slices.Equal(out.Pages[0].ChunkIDs, []string{"passage"}) {
				t.Fatalf("got %d bytes, %d pages, %d variants, %d truncated, selected length %d, err %v", len(wire), len(out.Pages), len(out.Variants), out.Truncated, len(out.Selected), err)
			}
			seen := newSeenIndex()
			seen.record("get_product", result)
			marks := resolveResponseMarks("Use this [[kit.test:root]].", seen, config.MaxAnswerProducts)
			if !slices.Equal(marks.Products, []string{"kit.test:root"}) || marks.NotReturned != 0 {
				t.Errorf("owner citation = %+v", marks)
			}
		})
	}
}

func TestVariantBudgetPreservesEvidenceAtLimit(t *testing.T) {
	const member = "kit.test:member"
	detail := graph.ProductDetailWithMentions{ProductDetail: graph.ProductDetail{
		Product: graph.Product{
			ID: "owner", Store: "kit.test", ProductID: "kit.test:root", Title: strings.Repeat("<", 4096), Link: "https://kit.test/root",
		},
		Features: []graph.ProductEvidence{},
		Pages: []graph.ProductPage{{
			ID: "manual", Title: "Implant manual", Source: "manual.txt", ChunkIDs: []string{"passage"},
		}},
	}}
	room := agentResultBudget - len(answerJSON(t, detail))
	detail.Brand = strings.Repeat("<", room/6) + strings.Repeat("x", room%6)
	const args = `{"id":"owner","with_mentions":false}`
	baseline := getProductWire(t, agentMentionStore{detail: detail}, args)
	if got := len(baseline); got != agentResultBudget {
		t.Fatalf("fixture without variants has %d bytes, want %d", got, agentResultBudget)
	}
	detail.Variants = []graph.ProductVariant{{ProductID: member}}
	t.Run("preserve_owner_and_page", func(t *testing.T) {
		wire := getProductWire(t, agentMentionStore{detail: detail}, args)
		if !slices.Equal(wire, baseline) {
			var got productDetailOut
			if err := json.Unmarshal(wire, &got); err != nil {
				t.Fatal(err)
			}
			t.Fatalf("adding a variant changed the fitted result: link %q, brand bytes %d, title bytes %d, pages %+v, variants_truncated %d",
				got.Link, len(got.Brand), len(got.Title), got.Pages, got.VariantsTruncated)
		}
	})
	t.Run("cite_trimmed_variant", func(t *testing.T) {
		detail.SelectedVariant = member
		s := &Server{store: agentMentionStore{detail: detail}}
		result, err := s.toolGetProduct(t.Context(), json.RawMessage(`{"product_id":"kit.test:member","with_mentions":false}`))
		if err != nil {
			t.Fatal(err)
		}
		var wire productDetailOut
		if err := json.Unmarshal([]byte(answerJSON(t, result)), &wire); err != nil || wire.SelectedVariant != "" || len(wire.Variants) != 0 {
			t.Fatalf("expected both wire variant fields to be trimmed: selected %q, variants %v, err %v", wire.SelectedVariant, wire.Variants, err)
		}
		seen := newSeenIndex()
		seen.record("get_product", result)
		cards := graph.ProductCards{Cards: map[string]graph.ProductCard{detail.ProductID: {Product: detail.Product}}}
		out := buildAnswer(answerRun{Text: "Use the kit [[" + member + "]].", Seen: seen}, cards, nil, "catalog")
		if len(out.Products) != 1 || out.Products[0].ProductID != detail.ProductID || out.Dropped != (answerDropped{}) {
			t.Fatalf("variant citation: %d cards, dropped %+v, want one owner card and no drops", len(out.Products), out.Dropped)
		}
	})
}

package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/alessiosavi/go-knowledge-graph/internal/config"
	"github.com/alessiosavi/go-knowledge-graph/internal/graph"
)

const lampSearch = `{"query":"lamps","kind":"product"}`

func answerJourneyStore() *answerHTTPStore {
	return answerJourneyStoreWithChunks("chunk-a", "chunk-b")
}

func answerJourneyStoreWithChunks(chunkA, chunkB string) *answerHTTPStore {
	a := answerCard(lampA, "a", answerEvidence("weight", "120 g"))
	b := answerCard(lampB, "b", answerEvidence("weight", "180 g"))
	c := answerCard(lampC, "c")
	return &answerHTTPStore{
		answerTestStore: &answerTestStore{
			productSearchToolStore: &productSearchToolStore{
				products: func(_ context.Context, _, domain string, _ int) ([]graph.Product, error) {
					if domain != answerTestDomain {
						return nil, fmt.Errorf("unexpected search scope %q", domain)
					}
					return []graph.Product{a.Product, b.Product, c.Product}, nil
				},
			},
			detail: graph.ProductDetailWithMentions{
				ProductDetail: graph.ProductDetail{Product: a.Product, Features: a.Features},
				ProductMentionFields: &graph.ProductMentionFields{Mentions: []graph.ProductChunkMention{
					{ChunkID: chunkA, Excerpt: "Lamp A weighs 120 g.", DocID: "doc-a"},
				}, MentionsTotal: 1},
			},
			readChunk: func(id string) (graph.Chunk, error) {
				switch id {
				case chunkA:
					return graph.Chunk{ID: id, DocID: "doc-a", Domain: answerTestDomain, Text: "Lamp A weighs 120 g."}, nil
				case chunkB:
					return graph.Chunk{ID: id, DocID: "doc-b", Domain: answerTestDomain, Text: "Lamp B weighs 180 g."}, nil
				default:
					return graph.Chunk{}, graph.ErrNotFound
				}
			},
		},
		cards: graph.ProductCards{Cards: map[string]graph.ProductCard{lampA: a, lampB: b, lampC: c}},
		docs: map[string]graph.ChunkDocument{
			chunkA: {DocumentID: "doc-a", Title: "Lamp A manual", Source: "manual-a.pdf"},
			chunkB: {DocumentID: "doc-b", Title: "Lamp B manual", Source: "manual-b.pdf"},
		},
	}
}

func answerJourneyProductDetailsStore() *answerProductDetailsHTTPStore {
	store := answerJourneyStoreWithChunks(responseChunkA, responseChunkB)
	details := make(map[string]graph.ProductDetail, len(store.cards.Cards))
	for _, card := range store.cards.Cards {
		details[card.ID] = graph.ProductDetail{Product: card.Product, Features: card.Features}
	}
	return &answerProductDetailsHTTPStore{answerHTTPStore: store, details: details}
}

type responseFixtureRequest struct {
	Input   string         `json:"input"`
	Domain  string         `json:"domain"`
	Context *AnswerContext `json:"context,omitempty"`
}

type fullResponseResult struct {
	responseResult
	Products []answerCardData `json:"products"`
}

func performAnswerJourney(t *testing.T, s *Server, body string) fullResponseResult {
	t.Helper()
	rr := postResponse(s, strings.TrimSuffix(body, "}")+`,"store":false,"include":["all"]}`)
	expectAnswerHTTP(t, rr, 200, "", "")
	var response fullResponseResult
	if err := json.Unmarshal(rr.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if response.Contract != "gkg-answer/2" || response.Status != "completed" {
		t.Fatalf("answer is not complete: %+v", response)
	}
	return response
}

func assertAnswerHydration(t *testing.T, store *answerHTTPStore, products, chunks []string) {
	t.Helper()
	if store.cardReads != 1 || store.documentReads != 1 ||
		!slices.Equal(store.hydratedProducts, products) || !slices.Equal(store.hydratedChunks, chunks) {
		t.Fatalf("hydration reads: cards=%d %v, documents=%d %v", store.cardReads, store.hydratedProducts, store.documentReads, store.hydratedChunks)
	}
}

func TestAnswerJourneyFind(t *testing.T) {
	store := answerJourneyStoreWithChunks(responseChunkA, responseChunkB)
	s, _ := newAnswerHTTPServer(t, store, 3,
		toolCallsReply(
			scriptedCall{"find", "search", lampSearch},
			scriptedCall{"open", "get_product", `{"id":"a"}`},
		),
		contentReply("Pick Lamp A [["+lampA+"]]. Lamp C is unsuitable."),
	)
	result := performAnswerJourney(t, s, validResponseInput)
	if result.OutputText != "Pick Lamp A. Lamp C is unsuitable." || len(result.Products) != 1 ||
		result.Products[0].ProductID != lampA || len(result.Products[0].Features) != 1 {
		t.Fatalf("find = %+v", result)
	}
	if result.Trace.Steps != 1 || !slices.Equal(result.Trace.Tools, []string{"search", "get_product"}) || result.Trace.MS < 0 {
		t.Errorf("trace = %+v", result.Trace)
	}
	assertAnswerHydration(t, store, []string{lampA}, nil)
}

func TestAnswerJourneyProductLimit(t *testing.T) {
	for _, tc := range []struct {
		name, configuredLimit, requestField string
		limit                               int
		cards                               []string
	}{
		{"default", "10", "", 10, []string{lampA, lampB, lampC}},
		{"server limit", "2", "", 2, []string{lampA, lampB}},
		{"caller lowers limit", "2", `,"max_products":1`, 1, []string{lampA}},
		{"caller cannot raise limit", "2", `,"max_products":10`, 2, []string{lampA, lampB}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("GKG_AGENT_ANSWER_MAX_PRODUCTS", tc.configuredLimit)
			cfg, err := config.Load("")
			if err != nil {
				t.Fatal(err)
			}
			store := answerJourneyStoreWithChunks(responseChunkA, responseChunkB)
			stub := newLLMStub(t,
				toolCallsReply(
					scriptedCall{"find", "search", lampSearch},
					scriptedCall{"chunks", "get_chunks", `{"ids":["` + responseChunkA + `","` + responseChunkB + `"],"with_products":false}`},
					scriptedCall{"open", "get_product", `{"id":"a"}`},
				),
				contentReply("Pick Lamp A [["+lampA+"]]. See [["+responseChunkA+"]] [["+responseChunkB+"]]. Lamp B and Lamp C fit too [[!alt:"+lampB+", "+lampC+"]]"),
			)
			cfg.Agent.Enabled = true
			cfg.Agent.AnswerEnabled = true
			cfg.Agent.BaseURL = stub.srv.URL
			cfg.Agent.MaxSteps = 1
			s := NewServer(cfg, nil, nil)
			s.store = store

			result := performAnswerJourney(t, s, responseBody(tc.requestField))
			stub.srv.Close()
			if len(result.Products) != 1 || result.Products[0].ProductID != lampA ||
				len(result.Alternatives) != len(tc.cards)-1 || len(result.Passages) != 2 || result.Dropped == nil || *result.Dropped != (answerDropped{}) {
				t.Errorf("answer = %+v, want %d cards and two passages", result, len(tc.cards))
			}
			// The date check needs all cited candidates before the output cap.
			assertAnswerHydration(t, store, []string{lampA, lampB, lampC}, []string{responseChunkA, responseChunkB})
			if len(stub.requests) != 2 {
				t.Fatalf("provider received %d turns, want initial and budget-final", len(stub.requests))
			}
			initial := requestMessages(t, stub.requests[0])[0]["content"].(string)
			finalMessages := requestMessages(t, stub.requests[1])
			final := finalMessages[0]["content"].(string)
			for _, prompt := range []string{initial, final} {
				if !strings.Contains(prompt, fmt.Sprintf("Use at most %d product markers.", tc.limit)) ||
					strings.Contains(prompt, "up to 5") {
					t.Errorf("prompt is missing the %d-product limit or still mentions 5", tc.limit)
				}
			}
			retrieval := fmt.Sprintf("open every product hit that may fit, up to %d. Request at most %d get_product calls per turn", tc.limit, cfg.Agent.ToolCallLimit())
			if !strings.Contains(initial, retrieval) {
				t.Errorf("initial prompt does not contain %q", retrieval)
			}
		})
	}
}

func TestAnswerJourneyRetrievalToolCallLimit(t *testing.T) {
	for _, tc := range []struct {
		name                       string
		configuredLimit, wantLimit int
	}{
		{"one call per turn", 1, 1},
		{"default", 0, 16},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := answerJourneyProductDetailsStore()
			calls := []scriptedCall{
				{"open-a", "get_product", `{"id":"a"}`},
				{"open-b", "get_product", `{"id":"b"}`},
				{"open-c", "get_product", `{"id":"c"}`},
			}
			replies := []stubResponse{toolCallReply("find", "search", lampSearch)}
			for batch := range slices.Chunk(calls, tc.wantLimit) {
				replies = append(replies, toolCallsReply(batch...))
			}
			replies = append(replies, contentReply("Try Lamp A [["+lampA+"]], Lamp B [["+lampB+"]], or Lamp C [["+lampC+"]]."))
			s, stub := newAnswerTestServer(t, store, 6, replies...)
			s.cfg.Agent.AnswerEnabled = true
			s.cfg.Agent.MaxCallsPerStep = tc.configuredLimit

			result := performAnswerJourney(t, s, validResponseInput)
			stub.srv.Close()
			if result.Trace.Steps != len(replies)-1 || len(stub.requests) != len(replies) || len(result.Warnings) != 0 {
				t.Fatalf("got %d model turns, trace %+v, and warnings %v, want %d turns including the answer", len(stub.requests), result.Trace, result.Warnings, len(replies))
			}
			prompt := requestMessages(t, stub.requests[0])[0]["content"].(string)
			wantRule := fmt.Sprintf("open every product hit that may fit, up to 10. Request at most %d get_product calls per turn, with searches and other tool calls counting toward the same limit. Continue on the next turn until you have opened them or the tool budget runs out.", tc.wantLimit)
			if !strings.Contains(prompt, wantRule) || strings.Contains(prompt, "all in one turn") || strings.Contains(prompt, "together in one turn") {
				t.Errorf("system prompt must instruct the model to continue lookups within its budget, want %q", wantRule)
			}
			ids := []string{lampA, lampB, lampC}
			toolResults := answerToolResults(t, stub, len(replies)-1)
			for i, call := range calls {
				detail := decodeAnswerToolResult[productDetailOut](t, toolResults[call.id])
				if detail.ProductID != ids[i] {
					t.Errorf("%s result = %s, want product %s", call.id, toolResults[call.id], ids[i])
				}
			}
			if len(result.Products) != len(ids) || result.Dropped == nil || *result.Dropped != (answerDropped{}) {
				t.Fatalf("answer = %+v, want all %d products opened and marked", result, len(ids))
			}
			for i, card := range result.Products {
				if card.ProductID != ids[i] {
					t.Errorf("card %d = %s, want %s", i, card.ProductID, ids[i])
				}
			}
			assertAnswerHydration(t, store.answerHTTPStore, ids, nil)
		})
	}
}

func TestAnswerJourneyCompare(t *testing.T) {
	store := answerJourneyStoreWithChunks(responseChunkA, responseChunkB)
	s, _ := newAnswerHTTPServer(t, store, 3,
		toolCallsReply(
			scriptedCall{"find", "search", lampSearch},
			scriptedCall{"chunks", "get_chunks", `{"ids":["` + responseChunkA + `","` + responseChunkB + `"],"with_products":false}`},
			scriptedCall{"open", "get_product", `{"id":"a"}`},
		),
		contentReply("Lamp A [["+lampA+"]] [["+responseChunkA+"]] is lighter than Lamp B [["+lampB+"]] [["+responseChunkB+"]]."),
	)
	result := performAnswerJourney(t, s, `{"input":"Compare the two lamps","domain":"catalog"}`)
	if len(result.Products) != 2 || result.Comparison == nil || len((*result.Comparison).Rows) != 1 ||
		(*result.Comparison).Rows[0].FeatureID != "weight" || len(result.Passages) != 2 {
		t.Fatalf("compare = %+v", result)
	}
	for i, id := range []string{"doc-a", "doc-b"} {
		if result.Passages[i].DocumentID != id {
			t.Errorf("passage %d = %+v", i, result.Passages[i])
		}
	}
	assertAnswerHydration(t, store, []string{lampA, lampB}, []string{responseChunkA, responseChunkB})
}

func TestAnswerJourneyCompareWithOneProductMarker(t *testing.T) {
	store := answerJourneyProductDetailsStore()
	s, stub := newAnswerTestServer(t, store, 1,
		toolCallsReply(
			scriptedCall{"open-a", "get_product", `{"id":"a"}`},
			scriptedCall{"open-b", "get_product", `{"id":"b"}`},
		),
		contentReply("Lamp A [["+lampA+"]] weighs 120 g, while Lamp B weighs 180 g."),
	)
	s.cfg.Agent.AnswerEnabled = true
	result := performAnswerJourney(t, s, `{"input":"Compare Lamp A and Lamp B by weight","domain":"catalog","max_products":1}`)
	stub.srv.Close()
	if strings.Join(strings.Fields(result.OutputText), " ") != "Lamp A weighs 120 g, while Lamp B weighs 180 g." ||
		len(result.Products) != 1 || result.Products[0].ProductID != lampA || result.Comparison != nil || result.Dropped == nil || *result.Dropped != (answerDropped{}) {
		t.Fatalf("answer = %+v, want a prose comparison with only the first product marked", result)
	}
	assertAnswerHydration(t, store.answerHTTPStore, []string{lampA}, nil)
	if len(stub.requests) != 2 || !slices.Equal(result.Warnings, []string{"budget_final"}) {
		t.Fatalf("want initial and budget-final turns, got %d requests and warnings %v", len(stub.requests), result.Warnings)
	}
	toolResults := answerToolResults(t, stub, 1)
	for callID, productID := range map[string]string{"open-a": lampA, "open-b": lampB} {
		if detail := decodeAnswerToolResult[productDetailOut](t, toolResults[callID]); detail.ProductID != productID {
			t.Errorf("%s result = %s, want product %s", callID, toolResults[callID], productID)
		}
	}
	initial := requestMessages(t, stub.requests[0])
	final := requestMessages(t, stub.requests[1])
	const wantRule = "Use at most 1 product markers. This cap takes precedence over the other product marker rules. If the shopper names more products than the cap allows, mark the first eligible products in the order the shopper named them, up to the cap, and compare the rest in prose without product markers."
	for _, msg := range []map[string]any{initial[0], final[0]} {
		if !strings.Contains(msg["content"].(string), wantRule) {
			t.Errorf("%s prompt must instruct the model to compare both named products under the marker cap, want %q", msg["role"], wantRule)
		}
	}
}

func TestAnswerJourneyDocumentPartSources(t *testing.T) {
	const keyA = `part:"catalog":"fixtures/acme-catalogue":""`
	const keyB = `part:"catalog-sub":"fixtures/acme-catalogue":""`
	store := answerJourneyStoreWithChunks(responseChunkA, responseChunkB)
	store.subdomains = []string{"catalog-sub"}
	store.docs = map[string]graph.ChunkDocument{
		"000000000000000000000000000000a1-c0": {DocumentID: "doc-a1", Title: "Acme Catalogue p001 008", Source: "fixtures/acme-catalogue-p001-008", SourceKind: "file", Domain: answerTestDomain},
		"000000000000000000000000000000a3-c0": {DocumentID: "doc-a2", Title: "Acme Catalogue P009 016 ", Source: "fixtures/acme-catalogue-p009-016", SourceKind: "file", Domain: answerTestDomain},
		"000000000000000000000000000000b1-c0": {DocumentID: "doc-b1", Title: "Acme Catalogue p001 008", Source: "fixtures/acme-catalogue-p001-008", SourceKind: "file", Domain: "catalog-sub"},
		"000000000000000000000000000000c1-c0": {DocumentID: "doc-manual", Source: "Fixture Manual", SourceKind: "file", Domain: answerTestDomain},
	}
	store.docs["000000000000000000000000000000a2-c0"] = store.docs["000000000000000000000000000000a1-c0"]
	store.docs["000000000000000000000000000000c2-c0"] = store.docs["000000000000000000000000000000c1-c0"]
	store.index = graph.BuildProductMentionIndex([]graph.ProductIdentifierObservation{
		{Product: store.cards.Cards[lampA].Product, Feature: "catalogue_code", ValueFold: new("AB12345")},
		{Product: store.cards.Cards[lampB].Product, Feature: "catalogue_code", ValueFold: new("CD12345")},
	})
	store.readChunk = func(id string) (graph.Chunk, error) {
		doc, ok := store.docs[id]
		if !ok {
			return graph.Chunk{}, graph.ErrNotFound
		}
		text := "Fixture excerpt."
		switch id {
		case "000000000000000000000000000000a1-c0", "000000000000000000000000000000a2-c0":
			text += " AB12345"
		case "000000000000000000000000000000a3-c0":
			text += " CD12345"
		}
		return graph.Chunk{ID: id, DocID: doc.DocumentID, Domain: doc.Domain, Text: text}, nil
	}

	cfg := enabledCfg("http://provider.invalid")
	cfg.Agent.AnswerEnabled = true
	s := NewServer(cfg, nil, nil)
	s.store = store
	replies := []stubResponse{
		toolCallsReply(
			scriptedCall{"read", "get_chunks", `{"ids":["000000000000000000000000000000a1-c0","000000000000000000000000000000a2-c0","000000000000000000000000000000a3-c0","000000000000000000000000000000b1-c0","000000000000000000000000000000c1-c0","000000000000000000000000000000c2-c0"]}`},
			scriptedCall{"open", "get_product", `{"id":"a"}`},
		),
		contentReply("Lamp A [[" + lampA + "]] and Lamp B [[" + lampB + "]]. See [[000000000000000000000000000000a3-c0]] [[000000000000000000000000000000c1-c0]] [[000000000000000000000000000000b1-c0]] [[000000000000000000000000000000a2-c0]] [[000000000000000000000000000000a1-c0]] [[000000000000000000000000000000c2-c0]]."),
	}
	s.llm.http.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		_ = r.Body.Close()
		if len(replies) == 0 {
			t.Fatal("unexpected extra simulated provider request")
		}
		reply := replies[0]
		replies = replies[1:]
		return &http.Response{StatusCode: reply.status, Header: http.Header{"Content-Type": {"application/json"}},
			Body: io.NopCloser(strings.NewReader(reply.body))}, nil
	})
	got := performAnswerJourney(t, s, validResponseInput)
	chunks := []string{"000000000000000000000000000000a3-c0", "000000000000000000000000000000c1-c0", "000000000000000000000000000000b1-c0", "000000000000000000000000000000a2-c0", "000000000000000000000000000000a1-c0", "000000000000000000000000000000c2-c0"}
	assertAnswerHydration(t, store, []string{lampA, lampB}, chunks)
	if len(got.Products) != 2 || !slices.Equal(got.Products[0].PassageIDs, []string{"000000000000000000000000000000a2-c0", "000000000000000000000000000000a1-c0"}) ||
		!slices.Equal(got.Products[1].PassageIDs, []string{"000000000000000000000000000000a3-c0"}) {
		t.Fatalf("card citations = %+v", got.Products)
	}
	wantSources := []answerSource{
		{Key: keyA, Kind: "part", Title: "Acme Catalogue", Documents: []answerSourceDocument{
			{DocumentID: "doc-a1", Title: store.docs["000000000000000000000000000000a1-c0"].Title, Source: store.docs["000000000000000000000000000000a1-c0"].Source,
				Label: "pp. 1–8", PageStart: new(1), PageEnd: new(8), PassageIDs: []string{"000000000000000000000000000000a2-c0", "000000000000000000000000000000a1-c0"}},
			{DocumentID: "doc-a2", Title: store.docs["000000000000000000000000000000a3-c0"].Title, Source: store.docs["000000000000000000000000000000a3-c0"].Source,
				Label: "pp. 9–16", PageStart: new(9), PageEnd: new(16), PassageIDs: []string{"000000000000000000000000000000a3-c0"}},
		}},
		{Key: "chunk:000000000000000000000000000000c1-c0", Kind: "passage", Title: "Fixture Manual", Documents: []answerSourceDocument{
			{DocumentID: "doc-manual", Source: "Fixture Manual", PassageIDs: []string{"000000000000000000000000000000c1-c0"}},
		}},
		{Key: keyB, Kind: "part", Title: "Acme Catalogue", Documents: []answerSourceDocument{
			{DocumentID: "doc-b1", Title: store.docs["000000000000000000000000000000b1-c0"].Title, Source: store.docs["000000000000000000000000000000b1-c0"].Source,
				Label: "pp. 1–8", PageStart: new(1), PageEnd: new(8), PassageIDs: []string{"000000000000000000000000000000b1-c0"}},
		}},
		{Key: "chunk:000000000000000000000000000000c2-c0", Kind: "passage", Title: "Fixture Manual", Documents: []answerSourceDocument{
			{DocumentID: "doc-manual", Source: "Fixture Manual", PassageIDs: []string{"000000000000000000000000000000c2-c0"}},
		}},
	}
	if !reflect.DeepEqual(got.Sources, wantSources) {
		t.Fatalf("sources = %s, want %s", answerJSON(t, got.Sources), answerJSON(t, wantSources))
	}
	wantParts := []*answerPassagePart{
		{SourceKey: keyA, PageStart: 9, PageEnd: 16}, nil,
		{SourceKey: keyB, PageStart: 1, PageEnd: 8},
		{SourceKey: keyA, PageStart: 1, PageEnd: 8},
		{SourceKey: keyA, PageStart: 1, PageEnd: 8}, nil,
	}
	if len(got.Passages) != len(chunks) {
		t.Fatalf("passages = %s", answerJSON(t, got.Passages))
	}
	for i, passage := range got.Passages {
		if passage.ChunkID != chunks[i] || passage.DocumentTitle != store.docs[chunks[i]].Title ||
			!reflect.DeepEqual(passage.Part, wantParts[i]) {
			t.Errorf("passage %d = %s, want %s and part %+v", i, answerJSON(t, passage), chunks[i], wantParts[i])
		}
	}
}

func TestAnswerJourneyDescribe(t *testing.T) {
	store := answerJourneyStoreWithChunks(responseChunkA, responseChunkB)
	s, _ := newAnswerHTTPServer(t, store, 3,
		toolCallReply("describe", "get_product", `{"id":"a"}`),
		contentReply("Lamp A [["+lampA+"]] weighs 120 g [["+responseChunkA+"]]."),
	)
	result := performAnswerJourney(t, s, `{"input":"Describe Lamp A","domain":"catalog"}`)
	if len(result.Products) != 1 || !slices.Equal(result.Products[0].PassageIDs, []string{responseChunkA}) || len(result.Passages) != 1 {
		t.Fatalf("describe = %+v", result)
	}
	passage := result.Passages[0]
	if passage.DocumentTitle != "Lamp A manual" || len(passage.Excerpts) != 1 || passage.Excerpts[0].Text != "Lamp A weighs 120 g." ||
		len(passage.Links) != 1 || passage.Links[0].Kind != "mention" {
		t.Errorf("passage = %+v", passage)
	}
	assertAnswerHydration(t, store, []string{lampA}, []string{responseChunkA})
}

func TestAnswerJourneyFollowUp(t *testing.T) {
	store := answerJourneyStoreWithChunks(responseChunkA, responseChunkB)
	s, stub := newAnswerHTTPServer(t, store, 3,
		toolCallsReply(
			scriptedCall{"find", "search", lampSearch},
			scriptedCall{"open", "get_product", `{"id":"a"}`},
		),
		contentReply("Try Lamp A [["+lampA+"]] and Lamp B [["+lampB+"]]."),
		toolCallReply("find", "search", lampSearch),
		contentReply("A [["+lampA+"]] weighs less than B [["+lampB+"]]."),
	)
	first := performAnswerJourney(t, s, validResponseInput)
	var ids []string
	for _, card := range first.Products {
		ids = append(ids, card.ProductID)
	}
	if !slices.Equal(ids, []string{lampA, lampB}) {
		t.Fatalf("first find products = %v", ids)
	}
	question := responseFixtureRequest{Input: "Which is lighter?", Domain: answerTestDomain, Context: &AnswerContext{
		ProductIDs: ids, History: []HistoryTurn{{Role: "assistant", Text: first.OutputText}},
	}}
	result := performAnswerJourney(t, s, answerJSON(t, question))
	stub.srv.Close()
	if len(result.Products) != 2 || result.Comparison == nil || !slices.Equal((*result.Comparison).ProductIDs, ids) {
		t.Fatalf("follow-up = %+v", result)
	}
	if len(stub.requests) != 4 {
		t.Fatalf("provider received %d requests, want 4", len(stub.requests))
	}
	want := "Conversation so far\nProducts on screen:\n" +
		answerJSON(t, lampA) + "\n" + answerJSON(t, lampB) + "\nCaller history delta:\nassistant: " +
		answerJSON(t, first.OutputText) + "\n\nNew question:\n" + question.Input
	for i, request := range stub.requests[2:] {
		msgs := requestMessages(t, request)
		if len(msgs) != 2+2*i || msgs[0]["role"] != "system" || msgs[1]["role"] != "user" || msgs[1]["content"] != want {
			t.Fatalf("follow-up turn %d messages = %+v", i+1, msgs)
		}
	}
}

func TestAnswerJourneyQuestionWithoutContext(t *testing.T) {
	const question = "Which is lighter?\nHow much lighter?"
	for _, tc := range []struct {
		name string
		ctx  *AnswerContext
	}{
		{"omitted", nil},
		{"empty object", &AnswerContext{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, stub := newAnswerHTTPServer(t, answerJourneyStore(), 3, contentReply("I need the product names."))
			body := answerJSON(t, responseFixtureRequest{Input: question, Domain: answerTestDomain, Context: tc.ctx})
			performAnswerJourney(t, s, body)
			stub.srv.Close()
			msgs := requestMessages(t, stub.requests[0])
			if len(msgs) != 2 || msgs[0]["role"] != "system" || msgs[1]["role"] != "user" || msgs[1]["content"] != question {
				t.Fatalf("expected system and one user message with the question alone, got %v", msgs)
			}
		})
	}
}

func TestAnswerJourneyPromptsHaveNoCatalogueExamples(t *testing.T) {
	store := answerJourneyStoreWithChunks(responseChunkA, responseChunkB)
	s, stub := newAnswerHTTPServer(t, store, 1,
		toolCallReply("find", "search", lampSearch),
		contentReply("Pick A [["+lampA+"]]."),
	)
	const question = "Which lamp should I pick?"
	result := performAnswerJourney(t, s, answerJSON(t, responseFixtureRequest{
		Input: question, Domain: answerTestDomain, Context: &AnswerContext{ProductIDs: []string{lampA, lampB}},
	}))
	stub.srv.Close()
	if len(stub.requests) != 2 || !slices.Equal(result.Warnings, []string{"budget_final"}) {
		t.Fatalf("want initial and budget-final turns, got %d requests and warnings %v", len(stub.requests), result.Warnings)
	}
	initial := requestMessages(t, stub.requests[0])
	final := requestMessages(t, stub.requests[1])
	want := "Conversation so far (reference only)\nProducts on screen:\n" +
		answerJSON(t, lampA) + "\n" + answerJSON(t, lampB) + "\n\nNew question:\n" + question
	if len(initial) != 2 || len(final) != 4 {
		t.Fatalf("expected 2 initial messages and 4 budget-final messages, got %d and %d", len(initial), len(final))
	}
	for _, msg := range []map[string]any{initial[1], final[1]} {
		if msg["role"] != "user" || msg["content"] != want {
			t.Errorf("expected the same user message in both turns, got %v", msg)
		}
	}
	for _, prompt := range []any{initial[0]["content"], final[0]["content"]} {
		prompt, ok := prompt.(string)
		if !ok || strings.Contains(prompt, askProductExample) || !strings.Contains(prompt, "[[product_id]]") {
			t.Error("answer prompt omitted citation instructions or included the ask catalogue example")
		}
	}
}

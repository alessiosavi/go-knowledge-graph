package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/alessiosavi/go-knowledge-graph/internal/config"
	"github.com/alessiosavi/go-knowledge-graph/internal/graph"
)

const wantResponseMarkerPlacement = "Place each product marker right after its name"
const wantResponseDisclosureRule = "Caller disclosure rules limit which details you answer or report as undocumented."
const wantResponseCountException = "If the caller's format limits the count, mark only as many products as the format allows."
const wantResponseNamedComparison = "If the budget prevents opening a named product, say so and leave it unmarked."

func TestResponsesCallerProductJourneys(t *testing.T) {
	const italian = "Answer in Italian in at most two sentences."
	const dimmable = "Trova una lampada con luce regolabile."
	const italianAnswer = "Consiglio Lamp A: ha una luce regolabile."
	const markedItalianAnswer = "Consiglio Lamp A [[" + lampA + "]]: ha una luce regolabile."
	longInstructions := strings.Repeat("Use a professional tone. Keep labels short. Use SQL-style identifiers only in technical examples. ", 38) +
		"Return a single HTML paragraph."
	for _, tc := range []struct {
		name, input, instructions, answer, output string
		opens, toolBudget                         int
		cards                                     []string
		rule                                      string
		named                                     bool
		price                                     string
	}{
		{
			name: "row_1_default", input: "Which desk lamps fit this space?", opens: 2,
			answer: "Lamp A[[" + lampA + "]] and Lamp B[[" + lampB + "]] fit.",
			output: "Lamp A and Lamp B fit.", cards: []string{lampA, lampB},
		},
		{
			name: "row_3_italian", input: dimmable, instructions: italian, opens: 3,
			answer: markedItalianAnswer, output: italianAnswer, cards: []string{lampA},
		},
		{
			name: "row_3_unmarked", input: dimmable, instructions: italian, opens: 3,
			answer: italianAnswer, output: italianAnswer,
		},
		{
			name: "replace_two_sentences_multiple_fits", input: "Quali lampade da scrivania sono compatte?",
			instructions: italian, opens: 3,
			answer: "Lamp A[[" + lampA + "]] e Lamp B[[" + lampB + "]] sono compatte. Solo Lamp A ha luce regolabile.",
			output: "Lamp A e Lamp B sono compatte. Solo Lamp A ha luce regolabile.", cards: []string{lampA, lampB},
		},
		{
			name: "replace_omits_requested_price", input: "Which desk lamp is dimmable, and what does it cost?",
			instructions: "Never mention prices.", opens: 3, price: "29.95 EUR",
			answer: "Lamp A[[" + lampA + "]] is dimmable.",
			output: "Lamp A is dimmable.", cards: []string{lampA}, rule: wantResponseDisclosureRule,
		},
		{
			name: "row_4_long_html", input: "Quale strumento della fixture serve per regolare la luce?",
			instructions: longInstructions, opens: 3,
			answer: "<p>Lamp A[[" + lampA + "]] ha luce regolabile.</p>",
			output: "<p>Lamp A ha luce regolabile.</p>", cards: []string{lampA},
		},
		{
			name: "row_5_json", input: "Which compact desk lamps fit?", opens: 2, toolBudget: 3,
			instructions: "Return a JSON object with exactly one product title in the title field.",
			answer:       `{"title":"Lamp A[[` + lampA + `]]"}`,
			output:       `{"title":"Lamp A"}`, cards: []string{lampA},
			rule: wantResponseCountException,
		},
		{
			name: "row_9_final_after_open", input: "What fits my request?", instructions: "Use one line.",
			opens: 1, toolBudget: 2, answer: "Lamp A[[" + lampA + "]] fits.",
			output: "Lamp A fits.", cards: []string{lampA},
		},
		{
			name: "row_9_final_after_search", input: "What fits my request?", instructions: "Use one line.",
			toolBudget: 1, answer: "I could not verify a suitable lamp.", output: "I could not verify a suitable lamp.",
		},
		{
			name: "named_comparison_budget_final", input: "Compare Lamp A and Lamp B.", instructions: "Use one sentence.",
			opens: 1, toolBudget: 2, named: true,
			answer: "Lamp A[[" + lampA + "]] is documented, but I could not open Lamp B within the tool budget.",
			output: "Lamp A is documented, but I could not open Lamp B within the tool budget.",
			cards:  []string{lampA}, rule: wantResponseNamedComparison,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			openCalls := []scriptedCall{
				{"open-a", "get_product", `{"id":"a"}`},
				{"open-b", "get_product", `{"id":"b"}`},
				{"open-c", "get_product", `{"id":"c"}`},
			}
			replies := []stubResponse{toolCallReply("search", "search", lampSearch)}
			if tc.opens > 0 {
				replies = append(replies, toolCallsReply(openCalls[:tc.opens]...))
			}
			replies = append(replies, contentReply(tc.answer))

			cfg := enabledCfg("http://mock.invalid")
			store := answerJourneyProductDetailsStore()
			for id, use := range map[string]string{
				"a": "Small desk lamp with adjustable brightness",
				"b": "Small desk lamp with fixed brightness",
				"c": "Floor lamp with fixed brightness",
			} {
				detail := store.details[id]
				detail.Features = append(detail.Features, answerEvidence("use", use))
				if id == "a" && tc.price != "" {
					detail.Features = append(detail.Features, answerEvidence("price", tc.price))
				}
				store.details[id] = detail
			}

			body := map[string]any{"input": tc.input}
			if tc.instructions != "" {
				body["instructions_mode"], body["instructions"] = "replace", tc.instructions
			}
			if tc.toolBudget > 0 {
				body["max_tool_calls"] = tc.toolBudget
			}
			response, requests := postCallerProductResponse(t, cfg, store, body, replies...)
			if response.Status != "completed" || response.OutputText != tc.output {
				t.Errorf("status = %q, output_text = %q, want completed and %q", response.Status, response.OutputText, tc.output)
			}
			if tc.name == "row_5_json" && !json.Valid([]byte(response.OutputText)) {
				t.Error("marker projection must preserve the caller's JSON")
			}
			var cards []string
			for _, card := range response.Products {
				cards = append(cards, card.ProductID)
			}
			if !slices.Equal(cards, tc.cards) {
				t.Errorf("card IDs = %v, want %v", cards, tc.cards)
			}

			if len(response.ToolCalls) != tc.opens+1 || response.ToolCalls[0].Tool != "search" ||
				!strings.Contains(string(response.ToolCalls[0].Result), lampA) ||
				!strings.Contains(string(response.ToolCalls[0].Result), lampB) {
				t.Fatalf("expected successful search and %d opens, got %+v", tc.opens, response.ToolCalls)
			}
			for i, call := range response.ToolCalls[1:] {
				wantID := []string{lampA, lampB, lampC}[i]
				if call.Tool != "get_product" || !strings.Contains(string(call.Result), wantID) {
					t.Errorf("tool call %d = %s %s, want successful get_product for %s", i+1, call.Tool, call.Result, wantID)
				}
			}

			if len(requests) != len(replies) {
				t.Fatalf("provider turns = %d, want %d", len(requests), len(replies))
			}
			for i, req := range requests {
				final := tc.toolBudget > 0 && i == len(requests)-1
				if final && (len(req.Tools) != 0 || req.ToolChoice != "") || !final && (len(req.Tools) == 0 || req.ToolChoice != "auto") {
					t.Errorf("provider turn %d has %d tools and choice %q (budget-final = %v)", i, len(req.Tools), req.ToolChoice, final)
				}
				fixed, caller, ok := strings.Cut(req.Messages[0].Content, `<caller_instructions nonce="`)
				_, caller, opened := strings.Cut(caller, "\">")
				caller, _, closed := strings.Cut(caller, `</caller_instructions nonce="`)
				if tc.instructions == "" && ok || tc.instructions != "" && (!ok || !opened || !closed || caller != tc.instructions) {
					t.Errorf("provider turn %d carried caller instructions %q, want %q", i, caller, tc.instructions)
				}
				rules := []string{wantResponseMarkerPlacement, tc.rule}
				if !tc.named {
					rules = append(rules, "mark every product you opened that fits the request")
					if !final {
						rules = append(rules, "open every product hit that may fit, up to 10.")
					}
				} else if !final {
					rules = append(rules, "When the shopper names or points to specific products, find and open each of them")
				}
				for _, rule := range rules {
					if !strings.Contains(fixed, rule) {
						t.Errorf("provider turn %d missing %q", i, rule)
					}
				}
			}
			if tc.price != "" && !slices.ContainsFunc(requests[len(requests)-1].Messages, func(message chatMessage) bool {
				return message.Role == "tool" && strings.Contains(message.Content, tc.price)
			}) {
				t.Error("price was missing from tool evidence on the provider wire")
			}
		})
	}
}

func TestReviewNestedJSONPreservation(t *testing.T) {
	const answer = `{"rows":[["Lamp A[[` + lampA + `]]"],["Lamp B[[` + lampB + `]]"]],"ratings":[[12345678901234567890123456789012]],"literal":"[[note text]]"}`
	const want = `{"rows":[["Lamp A"],["Lamp B"]],"ratings":[[12345678901234567890123456789012]],"literal":"[[note text]]"}`
	result, _ := postCallerProductResponse(t, enabledCfg("http://mock.invalid"), answerJourneyProductDetailsStore(), map[string]any{
		"input":             "Which desk lamps fit this space?",
		"instructions_mode": "replace",
		"instructions":      "Return JSON only with rows of product titles, ratings, and a literal.",
	},
		toolCallReply("search", "search", lampSearch),
		toolCallsReply(scriptedCall{"open-a", "get_product", `{"id":"a"}`}, scriptedCall{"open-b", "get_product", `{"id":"b"}`}),
		contentReply(answer),
	)
	if result.Status != "completed" || len(result.Products) != 2 ||
		result.Products[0].ProductID != lampA || result.Products[1].ProductID != lampB {
		t.Fatalf("want completed response with cards A and B, got %+v", result)
	}
	if !json.Valid([]byte(result.OutputText)) || result.OutputText != want {
		t.Errorf("output_text = %q, want %q", result.OutputText, want)
	}
}

func TestResponsesBudgetFinalWithNamedCatalogue(t *testing.T) {
	for _, mode := range []instructionsMode{"", instructionsAppend, instructionsReplace} {
		t.Run(fmt.Sprintf("mode=%q", mode), func(t *testing.T) {
			cfg := enabledCfg("http://mock.invalid")
			cfg.Agent.AnswerNamedProducts = true
			cfg.ProductText.Search = true
			cfg.Agent.CompactTokens = 3000
			store := answerJourneyProductDetailsStore()
			store.matchNames = func(context.Context, string, string) (graph.ProductNameMatches, error) {
				return graph.ProductNameMatches{{Span: "Lamp A", Total: 1, Products: []graph.Product{store.cards.Cards[lampA].Product}}}, nil
			}
			body := map[string]any{"input": "Describe Lamp A"}
			if mode != "" {
				body["instructions"], body["instructions_mode"] = "One paragraph.", mode
			}
			_, requests := postCallerProductResponse(t, cfg, store, body, contentReply("No evidence."))
			if len(requests) != 1 || len(requests[0].Tools) != 0 || requests[0].ToolChoice != "" {
				t.Fatalf("expected one tools-less request, got %d calls", len(requests))
			}
			req := requests[0]
			system, user := req.Messages[0].Content, req.Messages[1].Content
			if !strings.Contains(user, answerNamedProductsHeading) || !strings.Contains(user, lampA) {
				t.Fatal("budget-final request must keep catalogue data")
			}
			if strings.Contains(user, answerNamedProductsGuidance) || !strings.Contains(system, answerNamedProductsSystemRule) {
				t.Error("budget-final request must carry the catalogue data guard and omit the retrieval directive")
			}
			wire, err := marshalChatRequest(req)
			if err != nil {
				t.Fatal(err)
			}
			cfg.Agent.CompactTokens = (len(wire) + 2) / 3
			_, requests = postCallerProductResponse(t, cfg, store, body, contentReply("No evidence."))
			if len(requests) != 1 {
				t.Fatalf("budget-final wire of %d bytes must fit exactly at %d tokens", len(wire), cfg.Agent.CompactTokens)
			}
			cfg.Agent.CompactTokens--
			if _, requests := postCallerProductResponse(t, cfg, store, body); len(requests) != 0 {
				t.Fatal("sent a final request larger than the input ceiling")
			}
		})
	}
}

func TestResponsesReplaceCatalogueAtPreflightBoundary(t *testing.T) {
	cfg := enabledCfg("http://mock.invalid")
	cfg.Agent.AnswerNamedProducts = true
	cfg.ProductText.Search = true
	encoded, _ := json.Marshal(evidencePolicy)
	cfg.Agent.CompactTokens = 6008 + (len(encoded)-2+2)/3 // Account for the shared evidence rule on the cold wire.
	store := answerJourneyProductDetailsStore()
	store.matchNames = func(context.Context, string, string) (graph.ProductNameMatches, error) {
		return graph.ProductNameMatches{{Span: "Lamp A", Total: 1, Products: []graph.Product{store.cards.Cards[lampA].Product}}}, nil
	}
	body := map[string]any{
		"input":             "Does Lamp A fit on a small desk?",
		"instructions_mode": "replace",
		"instructions":      "Answer in Italian in at most two sentences. Do not mention prices or discounts.",
	}
	t.Run("previous_limit_falls_back_to_final", func(t *testing.T) {
		small := cfg
		small.Agent.CompactTokens = 4850
		result, requests := postCallerProductResponse(t, small, store, body, contentReply("I could not open Lamp A."))
		if len(requests) != 1 || len(requests[0].Tools) != 0 || result.Status != "completed" || len(result.ToolCalls) != 0 {
			t.Fatal("the previous limit must fall back to a tools-less final")
		}
	})
	result, requests := postCallerProductResponse(t, cfg, store, body,
		toolCallReply("open-a", "get_product", `{"id":"a"}`),
		contentReply("Lamp A[["+lampA+"]] è documentata."),
	)
	if len(requests) != 2 {
		t.Fatalf("provider turns = %d, want initial catalogue retrieval and an answer", len(requests))
	}
	lastWire, err := marshalChatRequest(requests[1])
	if err != nil {
		t.Fatal(err)
	}
	if spare := 3*cfg.Agent.CompactTokens - len(lastWire); spare < 0 || spare >= 3 {
		t.Fatalf("catalogue continuation must fit within one token of its boundary, spare bytes = %d", spare)
	}
	firstWire, err := marshalChatRequest(requests[0])
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("catalogue request: %d bytes initially, %d after the product open", len(firstWire), len(lastWire))
	if len(requests[0].Tools) == 0 || requests[0].ToolChoice != "auto" ||
		!strings.Contains(requests[0].Messages[1].Content, "Catalogue lookup:") ||
		!strings.Contains(requests[0].Messages[1].Content, lampA) {
		t.Error("initial provider request must carry tools and the catalogue match")
	}
	if result.Status != "completed" || len(result.ToolCalls) != 1 || result.ToolCalls[0].Tool != "get_product" ||
		len(result.Products) != 1 || result.Products[0].ProductID != lampA {
		t.Errorf("want an opened catalogue product and its card, got %+v", result)
	}
}

func postCallerProductResponse(t *testing.T, cfg config.Config, store *answerProductDetailsHTTPStore, body map[string]any, replies ...stubResponse) (responseResult, []chatRequest) {
	t.Helper()
	cfg.Agent.AnswerEnabled = true
	s := NewServer(cfg, nil, nil)
	s.store = store
	var requests []chatRequest
	s.llm.http = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		defer r.Body.Close()
		var req chatRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			return nil, err
		}
		if len(requests) >= len(replies) {
			return nil, fmt.Errorf("unexpected provider turn")
		}
		reply := replies[len(requests)]
		requests = append(requests, req)
		return &http.Response{StatusCode: reply.status, Body: io.NopCloser(strings.NewReader(reply.body))}, nil
	})}
	body["domain"], body["store"], body["include"] = answerTestDomain, false, []string{"tool_calls"}
	w := postResponse(s, answerJSON(t, body))
	expectAnswerHTTP(t, w, http.StatusOK, "", "")
	var result responseResult
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	return result, requests
}

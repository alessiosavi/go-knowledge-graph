package agent

import (
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
)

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
			name: "row_4_long_html", input: "Quale strumento della fixture serve per regolare la luce?",
			instructions: longInstructions, opens: 3,
			answer: "<p>Lamp A[[" + lampA + "]] ha luce regolabile.</p>",
			output: "<p>Lamp A ha luce regolabile.</p>", cards: []string{lampA},
		},
		{
			name: "row_5_json", input: "Which lamp fits?", opens: 1,
			instructions: "Return exactly one JSON object with a title field.",
			answer:       `{"title":"Lamp A[[` + lampA + `]]"}`,
			output:       `{"title":"Lamp A"}`, cards: []string{lampA},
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

			var requests []chatRequest
			cfg := enabledCfg("http://mock.invalid")
			cfg.Agent.AnswerEnabled = true
			s := NewServer(cfg, nil, nil)
			store := answerJourneyProductDetailsStore()
			for id, use := range map[string]string{
				"a": "Small desk lamp with adjustable brightness",
				"b": "Small desk lamp with fixed brightness",
				"c": "Floor lamp with fixed brightness",
			} {
				detail := store.details[id]
				detail.Features = append(detail.Features, answerEvidence("use", use))
				store.details[id] = detail
			}
			s.store = store
			s.llm.http = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				defer r.Body.Close()
				var req chatRequest
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					t.Fatal(err)
				}
				if len(requests) >= len(replies) {
					t.Fatal("unexpected provider turn")
				}
				reply := replies[len(requests)]
				requests = append(requests, req)
				return &http.Response{StatusCode: reply.status, Body: io.NopCloser(strings.NewReader(reply.body))}, nil
			})}

			body := map[string]any{"input": tc.input, "domain": answerTestDomain, "store": false, "include": []string{"tool_calls"}}
			if tc.instructions != "" {
				body["instructions_mode"], body["instructions"] = "replace", tc.instructions
			}
			if tc.toolBudget > 0 {
				body["max_tool_calls"] = tc.toolBudget
			}
			w := postResponse(s, answerJSON(t, body))
			expectAnswerHTTP(t, w, http.StatusOK, "", "")
			var response responseResult
			if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
				t.Fatal(err)
			}
			if response.Status != "completed" || response.OutputText != tc.output {
				t.Errorf("status = %q, output_text = %q, want completed and %q", response.Status, response.OutputText, tc.output)
			}
			var cards []string
			for _, card := range response.Products {
				cards = append(cards, card.ProductID)
			}
			if !slices.Equal(cards, tc.cards) {
				t.Errorf("card IDs = %v, want %v", cards, tc.cards)
			}

			if len(response.ToolCalls) != tc.opens+1 || response.ToolCalls[0].Tool != "search" ||
				!strings.Contains(string(response.ToolCalls[0].Result), lampA) {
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
				if !ok || !strings.Contains(fixed, "Keep product markers and cards in every requested output format") ||
					!strings.Contains(caller, tc.instructions) {
					t.Errorf("provider turn %d is missing the fixed marker policy or the caller instructions", i)
				}
			}
		})
	}
}

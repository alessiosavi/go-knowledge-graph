package agent

import (
	"context"
	"strings"
	"testing"

	"github.com/alessiosavi/go-knowledge-graph/internal/conversation"
	"github.com/alessiosavi/go-knowledge-graph/internal/graph"
)

func assertWithheldUnopenedCards(t *testing.T, logs string, want ...int) {
	t.Helper()
	rows := logRecords(t, logs, "agent ask")
	if len(rows) != len(want) {
		t.Fatalf("agent ask records = %d, want %d", len(rows), len(want))
	}
	for i, row := range rows {
		counts, _ := row["counts"].(map[string]any)
		if counts["withheld_unopened_cards"] != float64(want[i]) || counts["dropped_markers"] != 0.0 {
			t.Errorf("answer %d: counts = %v, want %d withheld_unopened_cards and no dropped markers", i+1, counts, want[i])
		}
	}
}

func TestCardsNeedAnOpenedRecord(t *testing.T) {
	const (
		listed = "We have no torches. Lamp A [[" + lampA + "]] and Lamp B [[!alt: " + lampB + "]] are not torches."
		both   = "Take Lamp A [[" + lampA + "]] or Lamp B [[" + lampB + "]]."
	)
	for _, tc := range []struct {
		name, fields string
		calls        []scriptedCall
		reply        string
		want         []string
		withheld     int
	}{
		{"only listed", "", []scriptedCall{{"s", "search", lampSearch}}, listed, nil, 2},
		{"failed open", "", []scriptedCall{{"s", "search", lampSearch}, {"p", "get_product", "{}"}}, both, nil, 2},
		{"one opened", "", []scriptedCall{{"s", "search", lampSearch}, {"p", "get_product", `{"id":"a"}`}}, both, []string{lampA, lampB}, 0},
		{"one opened, the other not named", "", []scriptedCall{{"s", "search", lampSearch}, {"p", "get_product", `{"id":"a"}`}},
			"Lamp A [[" + lampA + "]] fits your desk [[" + lampB + "]].", []string{lampA}, 1},
		{"one opened, half of the other's name", "", []scriptedCall{{"s", "search", lampSearch}, {"p", "get_product", `{"id":"a"}`}},
			"Lamp A [[" + lampA + "]] fits. Another lamp [[!alt: " + lampB + "]] is smaller.", []string{lampA}, 1},
		{"one opened, the other on screen", `"context":{"product_ids":["` + lampB + `"]}`, []scriptedCall{{"s", "search", lampSearch}, {"p", "get_product", `{"id":"a"}`}},
			"Lamp A [[" + lampA + "]] is brighter than this one [[" + lampB + "]].", []string{lampA, lampB}, 0},
		{"one opened, the other named in escaped JSON", "", []scriptedCall{{"s", "search", lampSearch}, {"p", "get_product", `{"id":"a"}`}},
			`{"best":"Lamp A [[` + lampA + `]]","second":"L\u0061mp \u0042 [[` + lampB + `]]"}`, []string{lampA, lampB}, 0},
		{"on screen", `"context":{"product_ids":["` + lampB + `"]}`, []scriptedCall{{"s", "search", lampSearch}}, both, []string{lampB}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureAskLogs(t)
			s, _ := newAnswerHTTPServer(t, answerJourneyStore(), 2, toolCallsReply(tc.calls...), contentReply(tc.reply))
			fields := `,"include":["all"]`
			if tc.fields != "" {
				fields += "," + tc.fields
			}
			out := checkResponse(t, postResponse(s, responseBody(fields)))
			assertTermCards(t, out, tc.want)
			assertWithheldUnopenedCards(t, logs.String(), tc.withheld)
			text := string(out["output_text"])
			if strings.Contains(text, "Lamp A") != strings.Contains(tc.reply, "Lamp A") || strings.Contains(text, "Lamp B") != strings.Contains(tc.reply, "Lamp B") || strings.Contains(text, "[[") {
				t.Errorf("output_text = %s, want the names of the reply and no markers", text)
			}
			if len(tc.want) == 0 && string(out["comparison"]) != "null" {
				t.Errorf("comparison = %s without cards", out["comparison"])
			}
		})
	}
}

// The caller may name a product by a variant ID that differs from its card.
func TestCardOfAnUnopenedVariantOnScreen(t *testing.T) {
	const variant = "shop.example:variant"
	store := &responseAliasStore{answerHTTPStore: answerJourneyStore(), aliases: map[string]string{variant: lampA}}
	s, _ := newAnswerTestServer(t, store, 2, toolCallReply("s", "search", lampSearch),
		contentReply("You are looking at Lamp A [["+lampA+"]], not at Lamp B [["+lampB+"]]."))
	s.cfg.Agent.AnswerEnabled = true
	out := checkResponse(t, postResponse(s, responseBody(`,"include":["all"],"context":{"product_ids":["`+variant+`"]}`)))
	assertTermCards(t, out, []string{lampA})
}

// A reply without a best product still resolves the variant on screen.
func TestAlternativeCardOfAnUnopenedVariantOnScreen(t *testing.T) {
	const variant = "shop.example:variant"
	for _, calls := range [][]scriptedCall{
		{{"s", "search", lampSearch}},
		{{"s", "search", lampSearch}, {"p", "get_product", `{"id":"a"}`}},
	} {
		store := &responseAliasStore{answerHTTPStore: answerJourneyStore(), aliases: map[string]string{variant: lampB}}
		s, _ := newAnswerTestServer(t, store, 2, toolCallsReply(calls...), contentReply("This one could work [[!alt: "+lampB+"]]."))
		s.cfg.Agent.AnswerEnabled = true
		out := checkResponse(t, postResponse(s, responseBody(`,"include":["all"],"store":false,"context":{"product_ids":["`+variant+`"]}`)))
		if got := string(out["alternatives"]); !strings.Contains(got, lampB) {
			t.Errorf("%d calls: alternatives = %s, want Lamp B", len(calls), got)
		}
	}
}

// The final turn drops the latest tool rounds when its prompt is too long.
func TestTrimmedRecordIsNotOpened(t *testing.T) {
	for _, tc := range []struct {
		tokens int
		want   []string
	}{{9000, nil}, {50000, []string{lampA, lampB}}} {
		store := answerJourneyStore()
		store.detail.ProductTextFields = &graph.ProductTextFields{
			Texts: []graph.ProductText{{Key: "long", Text: strings.Repeat("Long text. ", 2000)}},
		}
		s, stub := newAnswerHTTPServer(t, store, 2, toolCallReply("s", "search", lampSearch),
			toolCallReply("open", "get_product", `{"id":"a","with_texts":true}`),
			contentReply("Take Lamp A [["+lampA+"]] or Lamp B [["+lampB+"]]."))
		s.cfg.Agent.CompactTokens = tc.tokens
		out := checkResponse(t, postResponse(s, responseBody(`,"include":["all"]`)))
		stub.srv.Close()
		last := string(stub.requestBodies[len(stub.requestBodies)-1])
		if len(stub.requestBodies) != 3 || strings.Contains(last, "Long text.") != (tc.want != nil) || !strings.Contains(last, lampB) {
			t.Fatalf("%d tokens: %d requests, the last one holds the record: %t", tc.tokens, len(stub.requestBodies), strings.Contains(last, "Long text."))
		}
		assertTermCards(t, out, tc.want)
	}
}

// Of several opened records, only those the final turn still holds count.
func TestTrimmedRecordAmongOthersIsNotOpened(t *testing.T) {
	for _, tc := range []struct {
		tokens int
		want   []string
	}{{9000, []string{lampA}}, {50000, []string{lampA, lampB}}} {
		store := answerJourneyProductDetailsStore()
		long := store.details["b"]
		long.ProductTextFields = &graph.ProductTextFields{
			Texts: []graph.ProductText{{Key: "long", Text: strings.Repeat("Long text. ", 2000)}},
		}
		store.details["b"] = long
		s, stub := newAnswerTestServer(t, store, 2,
			toolCallsReply(scriptedCall{"s", "search", lampSearch}, scriptedCall{"a", "get_product", `{"id":"a"}`}),
			toolCallReply("b", "get_product", `{"id":"b","with_texts":true}`),
			contentReply("Lamp A [["+lampA+"]] is brighter than the other one [["+lampB+"]]."))
		s.cfg.Agent.AnswerEnabled = true
		s.cfg.Agent.CompactTokens = tc.tokens
		out := checkResponse(t, postResponse(s, responseBody(`,"include":["all"]`)))
		stub.srv.Close()
		last := string(stub.requestBodies[len(stub.requestBodies)-1])
		if len(stub.requestBodies) != 3 || strings.Contains(last, "Long text.") != (len(tc.want) == 2) {
			t.Fatalf("%d tokens: %d requests, the last one holds the long record: %t", tc.tokens, len(stub.requestBodies), strings.Contains(last, "Long text."))
		}
		assertTermCards(t, out, tc.want)
	}
}

// The evidence ledger of a stored conversation stands for its earlier reads.
func TestCardsCarriedByAConversation(t *testing.T) {
	logs := captureAskLogs(t)
	s, _ := newAnswerHTTPServer(t, answerJourneyStore(), 2,
		toolCallReply("p", "get_product", `{"id":"a"}`),
		contentReply("Lamp A [["+lampA+"]] fits."),
		toolCallReply("s", "search", lampSearch),
		contentReply("Lamp A [["+lampA+"]] is still the best. Lamp C [["+lampC+"]] is no torch."),
	)
	s.SetConversationStore(conversation.NewMemory(conversation.MemoryOptions{}))
	first := checkResponse(t, postResponse(s, responseBody(`,"include":["all"]`)))
	assertTermCards(t, first, []string{lampA})
	second := checkResponse(t, postResponse(s, `{"input":"And a torch?","domain":"catalog","include":["all"],"previous_response_id":`+string(first["id"])+`}`))
	assertTermCards(t, second, []string{lampA})
	assertWithheldUnopenedCards(t, logs.String(), 0, 1)
}

// A record clipped to an empty placeholder never reached the model.
func TestClippedRecordIsNotOpened(t *testing.T) {
	for _, room := range []int{2, 100000} {
		s, _ := newAnswerHTTPServer(t, answerJourneyStore(), 2, contentReply("unused"))
		s.cfg.Agent.ContextBudgetKB = 200
		answer := &answerLoopState{answerRun: answerRun{Seen: newSeenIndex()}, stores: []string{"shop.example"}}
		ctx := ensureAnswerScope(context.WithValue(t.Context(), answerModeKey{}, answer), answerTestDomain)
		transcript := toolTranscript{bytes: s.contextBudgetBytes() - room, limitToolResults: true, roundStarts: []int{2}}
		var call toolCall
		call.Function.Name, call.Function.Arguments = "get_product", `{"id":"a"}`
		visible, err := s.runToolBatch(ctx, []toolCall{call}, &transcript, nil)
		if err != nil || len(visible) != 1 || (visible[0] == "{}") != (room == 2) {
			t.Fatalf("room %d: visible = %v, %v", room, visible, err)
		}
		if want := map[bool]int{false: 1}[room == 2]; len(answer.opened) != want || answer.opened[lampA] != want {
			t.Errorf("room %d: opened = %v", room, answer.opened)
		}
	}
}

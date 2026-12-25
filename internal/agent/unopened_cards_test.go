package agent

import (
	"context"
	"strings"
	"testing"

	"github.com/alessiosavi/go-knowledge-graph/internal/conversation"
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
			if !strings.Contains(text, "Lamp A") || !strings.Contains(text, "Lamp B") || strings.Contains(text, "[[") {
				t.Errorf("output_text = %s, want both names and no markers", text)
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
		transcript := toolTranscript{bytes: s.contextBudgetBytes() - room, limitToolResults: true}
		var call toolCall
		call.Function.Name, call.Function.Arguments = "get_product", `{"id":"a"}`
		visible, err := s.runToolBatch(ctx, []toolCall{call}, &transcript, nil)
		if err != nil || len(visible) != 1 || (visible[0] == "{}") != (room == 2) {
			t.Fatalf("room %d: visible = %v, %v", room, visible, err)
		}
		if answer.opened != (room != 2) {
			t.Errorf("room %d: opened = %t", room, answer.opened)
		}
	}
}

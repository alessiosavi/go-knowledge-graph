package agent

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"testing"
	"testing/cryptotest"

	"github.com/alessiosavi/go-knowledge-graph/internal/conversation"
	"github.com/alessiosavi/go-knowledge-graph/internal/vocabulary"
)

type termParityGolden struct {
	RequestSHA256 [2]string       `json:"request_sha256"`
	HTTPStatus    int             `json:"http_status"`
	Reply         json.RawMessage `json:"reply"`
}

func TestTermBaseWireAndReplyParity(t *testing.T) {
	// Captured on origin/main (734b952). Hash the exact provider request
	// bytes, including whitespace, as in the other prompt golden tests.
	data, err := os.ReadFile("testdata/term_base_parity.json")
	if err != nil {
		t.Fatal(err)
	}
	var goldens map[string]termParityGolden
	if err := json.Unmarshal(data, &goldens); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, route, mode string
		active, stored    bool
	}{
		{name: "responses/no-vocabulary/append", route: "responses", mode: "append"},
		{name: "responses/no-vocabulary/replace", route: "responses", mode: "replace"},
		{name: "responses/unapplied/append", route: "responses", mode: "append", active: true},
		{name: "responses/unapplied/replace", route: "responses", mode: "replace", active: true},
		{name: "responses/stored/append", route: "responses", mode: "append", active: true, stored: true},
		{name: "responses/stored/replace", route: "responses", mode: "replace", active: true, stored: true},
		{name: "answer", route: "answer", active: true},
		{name: "ask", route: "ask", active: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cryptotest.SetGlobalRandom(t, 41)
			s, stub := newAnswerHTTPServer(t, answerJourneyStore(), 1,
				toolCallReply("ordinary", "search", lampSearch), contentReply("The first lamp [["+lampA+"]]."))
			if tc.active {
				s.SetVocabulary(VocabularyStartup{active: map[string]vocabulary.Active{
					answerTestDomain: {
						Scope: vocabulary.Scope{Domain: answerTestDomain, Store: "shop.example"},
						Vocabulary: vocabulary.Vocabulary{Terms: []vocabulary.Term{{
							ID: "amber-band", Phrases: []string{termJourneyPhrase},
							Readings: []vocabulary.Reading{{ID: "drive", Label: termJourneyDrive, PickPhrases: []string{"drive"}}},
						}}},
					},
				}})
			}
			body := `{"question":"` + termJourneyPhrase + `","domain":"` + answerTestDomain + `"}`
			var reply *httptest.ResponseRecorder
			switch tc.route {
			case "responses":
				ask := "What about the " + termJourneyPhrase + "?"
				req := map[string]any{
					"input": "Show lamps", "store": tc.stored, "instructions": "Use short sentences.", "instructions_mode": tc.mode,
					"context": AnswerContext{History: []HistoryTurn{{Role: "user", Text: ask}, {Role: "assistant", Text: "Which meaning?"}}},
				}
				if tc.stored {
					memory := conversation.NewMemory(conversation.MemoryOptions{})
					s.SetConversationStore(memory)
					req["previous_response_id"] = seedCompactionReplay(t, memory, conversation.Turn{Input: ask, Output: "Which meaning?"})
					delete(req, "context")
				}
				reply = termPost(s, t.Context(), req)
			case "answer":
				reply = postAnswer(t, s, body)
			case "ask":
				reply = postAsk(t, s.AskHandler(), body)
			}
			stub.srv.Close()
			want, ok := goldens[tc.name]
			if !ok {
				t.Fatal("missing base golden")
			}
			if reply.Code != want.HTTPStatus || len(stub.requestBodies) != len(want.RequestSHA256) {
				t.Fatalf("HTTP %d from %d provider calls: %s", reply.Code, len(stub.requestBodies), reply.Body)
			}
			for i, raw := range stub.requestBodies {
				if got := fmt.Sprintf("%x", sha256.Sum256(raw)); got != want.RequestSHA256[i] {
					t.Errorf("provider request %d digest = %s, want %s", i+1, got, want.RequestSHA256[i])
				}
			}
			got := normalizeTermParityReply(t, reply.Body.Bytes())
			var expected bytes.Buffer
			if err := json.Compact(&expected, want.Reply); err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(got, expected.Bytes()) {
				t.Errorf("reply differs from base\ngot  %s\nwant %s", got, &expected)
			}
		})
	}
}

func normalizeTermParityReply(t *testing.T, body []byte) []byte {
	t.Helper()
	var reply map[string]json.RawMessage
	if err := json.Unmarshal(body, &reply); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"id", "conversation_id", "created_at"} {
		delete(reply, key)
	}
	if raw := reply["trace"]; raw != nil {
		var trace map[string]json.RawMessage
		if err := json.Unmarshal(raw, &trace); err != nil {
			t.Fatal(err)
		}
		delete(trace, "ms")
		var err error
		reply["trace"], err = json.Marshal(trace)
		if err != nil {
			t.Fatal(err)
		}
	}
	raw, err := json.Marshal(reply)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

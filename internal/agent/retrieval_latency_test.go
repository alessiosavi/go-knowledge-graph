package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/alessiosavi/go-knowledge-graph/internal/graph"
)

// Run this same file as a test overlay at the comparison revision. Measure
// the whole handler including loopback model calls and serialization. The
// scripted model adds no artificial delay. This measures local overhead,
// not remote model latency.
func TestScriptedRetrievalLatency(t *testing.T) {
	if os.Getenv("GKG_SCRIPTED_LATENCY") == "" {
		t.Skip("paired offline measurement")
	}
	trials := []struct {
		name, question, query string
		structured, follow    bool
	}{
		{"answer", "Find lamps", "lamps", false, false},
		{"structured", "Find lamps", "lamps", true, false},
		{"follow", "Which is lighter?", "lamps", true, true},
		{"exact", "LX12345", "LX12345", true, false},
		{"approximate", "Luanris", "Luanris", true, false},
		{"terminology", "Silver pulse", "silver", false, false},
	}
	for i := range 31 {
		for j := range trials {
			tc := trials[(i+j)%len(trials)]
			st := answerJourneyStore()
			st.chunks = []graph.ChunkSearchRow{{ID: "chunk-a", DocID: "doc-a", Domain: answerTestDomain, Text: "The silver pulse indicates a pending update."}}
			p := st.cards.Cards[lampA].Product
			if tc.name == "exact" {
				p.Title = "LX12345"
			} else if tc.name == "approximate" {
				p.Title = "Lunaris"
			}
			st.products = func(context.Context, string, string, int) ([]graph.Product, error) { return []graph.Product{p}, nil }
			req := AnswerRequest{Domain: answerTestDomain, Question: tc.question}
			if tc.follow {
				req.Context = &AnswerContext{ProductIDs: []string{lampA, lampB}}
			}
			args := fmt.Sprintf(`{"query":%q,"kind":"product"}`, tc.query)
			s, stub := newAnswerHTTPServer(t, st, 3, toolCallReply("find", "search", args), contentReply("Which item do you mean?"))
			body := answerJSON(t, req)
			var content string
			start := time.Now()
			if tc.structured {
				rr := postAnswer(t, s, body)
				var out AnswerResponse
				if rr.Code != 200 || json.Unmarshal(rr.Body.Bytes(), &out) != nil || !out.Complete {
					t.Fatalf("%s %d", tc.name, rr.Code)
				}
				content = out.Summary
			} else {
				rr := postAsk(t, s.AskHandler(), body)
				var out AskResponse
				if rr.Code != 200 || json.Unmarshal(rr.Body.Bytes(), &out) != nil {
					t.Fatalf("%s %d", tc.name, rr.Code)
				}
				content = out.Answer
			}
			elapsed := time.Since(start)
			stub.srv.Close()
			if strings.TrimSpace(content) == "" || len(stub.requestBodies) != 2 {
				t.Fatal(tc.name, "empty or unexpected model calls")
			}
			if i != 0 {
				t.Logf("latency %s %d", tc.name, elapsed.Microseconds())
			}
		}
	}
}

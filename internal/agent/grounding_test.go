package agent

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/alessiosavi/go-knowledge-graph/internal/graph"
)

// Synthetic fixtures reproduce the two independent contexts without archiving
// customer documents, model traffic or catalogue records.
func terminologyStore() *answerHTTPStore {
	st := answerJourneyStore()
	st.chunks = []graph.ChunkSearchRow{
		{ID: "noise", Domain: "catalog", DocID: "other", Text: "Il colore rosso."},
		{ID: "chunk-a", Domain: "catalog", DocID: "doc-a", Text: "Anello rosso sul micromotore. Aumenta la velocità e riduce la coppia."},
		{ID: "copy", Domain: "catalog", DocID: "doc-a", Text: "Anello rosso sul micromotore. Aumenta la velocità e riduce la coppia."},
		{ID: "chunk-b", Domain: "catalog", DocID: "doc-b", Text: "L’anello rosso riguarda la tenuta del mandrino e la nebulizzazione."},
	}
	return st
}

func TestAnswerStructuredEvidenceParity(t *testing.T) {
	for _, structured := range []bool{false, true} {
		st := terminologyStore()
		s, stub := newAnswerHTTPServer(t, st, 3, toolCallReply("find", "search", `{"query":"rosso","kind":"product","limit":3}`), contentReply("1:5 ISO 25 NiTi [["+lampA+"]]"))
		var answer string
		if structured {
			r := performAnswerJourney(t, s, `{"question":"Anello rosso","domain":"catalog"}`)
			if len(r.Products) != 0 || len(r.Passages) != 2 {
				t.Errorf("products=%d passages=%d", len(r.Products), len(r.Passages))
			}
			answer = r.Summary
		} else {
			r, err := s.Ask(context.Background(), AskRequest{Question: "Anello rosso", Domain: "catalog"})
			if err != nil {
				t.Fatal(err)
			}
			answer = r.Answer
		}
		stub.srv.Close()
		if len(stub.requestBodies) != 2 {
			t.Fatal("unexpected turn count", len(stub.requestBodies))
		}
		var req chatRequest
		if err := json.Unmarshal(stub.requestBodies[1], &req); err != nil {
			t.Fatal(err)
		}
		visible := req.Messages[len(req.Messages)-1].Content
		for _, token := range []string{"micromotore", "mandrino"} {
			if strings.Count(visible, token) != 1 || !strings.Contains(answer, token) {
				t.Errorf("structured=%t missing %s in evidence or answer %q", structured, token, answer)
			}
		}
		if strings.Contains(answer, "1:5") || strings.Contains(answer, "ISO 25") || strings.Contains(answer, "NiTi") {
			t.Errorf("unsupported draft %q", answer)
		}
	}
}

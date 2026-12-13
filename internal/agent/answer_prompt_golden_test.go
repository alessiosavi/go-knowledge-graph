package agent

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"testing"

	"github.com/alessiosavi/go-knowledge-graph/internal/graph"
)

// TestAnswerV1PromptGolden pins the raw provider bodies for the initial and
// budget-final turns of /v1/agent/answer, including system, user and final prompts.
func TestAnswerV1PromptGolden(t *testing.T) {
	const question = "What about Lamp A?"
	const fixture = "testdata/answer_v1_prompt.sha256"
	var got bytes.Buffer
	for _, named := range []bool{false, true} {
		for _, search := range []bool{false, true} {
			for _, products := range []int{1, 10} {
				for _, calls := range []int{1, 16} {
					for _, history := range []bool{false, true} {
						for _, children := range []bool{false, true} {
							name := fmt.Sprintf("named=%t/search=%t/N=%d/L=%d/context=%t/children=%t", named, search, products, calls, history, children)
							t.Run(name, func(t *testing.T) {
								store := answerJourneyStore()
								store.matchNames = func(context.Context, string, string) (graph.ProductNameMatches, error) {
									return graph.ProductNameMatches{{Span: "Lamp A", Total: 1, Products: []graph.Product{store.cards.Cards[lampA].Product}}}, nil
								}
								if children {
									store.subdomains = []string{"catalog-child", "catalog-sibling"}
								}
								s, stub := newAnswerHTTPServer(t, store, 1, toolCallReply("c1", "get_product", `{"id":"a"}`), contentReply("Lamp A [["+lampA+"]]."))
								s.cfg.Agent.AnswerNamedProducts = named
								s.cfg.ProductText.Search = search
								s.cfg.Agent.MaxCallsPerStep = calls
								req := AnswerRequest{Domain: answerTestDomain, Question: question, MaxProducts: products}
								if history {
									req.Context = &AnswerContext{ProductIDs: []string{lampB}, History: []HistoryTurn{{Role: "user", Text: "Compare Lamp B"}}}
								}
								expectAnswerHTTP(t, postAnswer(t, s, answerJSON(t, req)), 200, "", "")
								stub.srv.Close()
								if len(stub.requestBodies) != 2 {
									t.Fatalf("got %d provider requests, want initial and budget-final turns", len(stub.requestBodies))
								}
								fmt.Fprintf(&got, "%s %x %x\n", name, sha256.Sum256(stub.requestBodies[0]), sha256.Sum256(stub.requestBodies[1]))
							})
						}
					}
				}
			}
		}
	}
	if t.Failed() {
		return
	}
	if *update {
		if err := os.WriteFile(fixture, got.Bytes(), 0644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(fixture)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got.Bytes(), want) {
		gotLines, wantLines := bytes.Split(got.Bytes(), []byte("\n")), bytes.Split(want, []byte("\n"))
		if len(gotLines) != len(wantLines) {
			t.Fatalf("got %d golden rows, want %d", len(gotLines)-1, len(wantLines)-1)
		}
		for i, line := range gotLines {
			if !bytes.Equal(line, wantLines[i]) {
				t.Errorf("provider request bytes changed:\n got %s\nwant %s", line, wantLines[i])
			}
		}
	}
}

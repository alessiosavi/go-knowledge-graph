package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/alessiosavi/go-knowledge-graph/internal/agent"
	"github.com/alessiosavi/go-knowledge-graph/internal/config"
	"github.com/alessiosavi/go-knowledge-graph/internal/graph"
)

func paidEvalFixture(t *testing.T, url string, stream bool, allot string, questions ...map[string]any) (agentEvalFixture, evalAgentOptions, config.Config) {
	t.Helper()
	d := t.TempDir()
	f := agentEvalFixture{
		questions: filepath.Join(d, "questions.jsonl"), out: filepath.Join(d, "answers.jsonl"),
		ledger: filepath.Join(d, "llm.jsonl"), manifest: strings.Repeat("a", 64),
		runID: "review", allotment: allot,
	}
	writeJudgeEvalInput(t, f.questions, questions...)
	f.setLedger(t, "DS", agentEvalTestModel)
	opt := evalAgentOptions{questions: f.questions, out: f.out, arm: "DS", family: "A", runID: f.runID,
		manifest: f.manifest, ledger: f.ledger, genesis: f.genesis, allotment: f.allotment, stopFile: filepath.Join(d, "stop.json")}
	cfg := config.Config{Agent: config.AgentConfig{Enabled: true, AnswerEnabled: true, BaseURL: url, Model: agentEvalTestModel, Auth: config.AuthStatic, Stream: stream, MaxTokens: new(2048)}}
	return f, opt, cfg
}

func paidEvalQuestion(id string, stream bool) map[string]any {
	q := agentEvalQuestion(id, stream)
	q["domain"] = evalAnswerTestDomain
	return q
}

type paidEvalVectorStore struct{ evalSafetyStore }

func (paidEvalVectorStore) EntityTextSearchIn(_ context.Context, q string, _ graph.Scope, _ int) ([]graph.EntitySearchRow, error) {
	return []graph.EntitySearchRow{{ID: "keyword" + q, Name: "Keyword-" + q, Domain: evalAnswerTestDomain}, {ID: "vector" + q, Name: "Vector-" + q, Domain: evalAnswerTestDomain}}, nil
}

func (paidEvalVectorStore) EntityVectorSearch(_ context.Context, vec []float64, _ int) ([]string, error) {
	if vec[0] == 1 {
		return []string{"vectorA"}, nil
	}
	return []string{"vectorB"}, nil
}

func TestReviewEmbeddingSerializationChangesAnswer(t *testing.T) {
	es := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Input []string `json:"input"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			return
		}
		time.Sleep(900 * time.Millisecond)
		vector := "1"
		if req.Input[0] == "B" {
			vector = "2"
		}
		io.WriteString(w, `{"data":[{"index":0,"embedding":[`+vector+`]}]}`)
	}))
	defer es.Close()
	run := func(flagged bool) string {
		srv, _ := startAgentEvalProvider(t, func(w http.ResponseWriter, n int, req agentEvalWireRequest) {
			if n == 0 {
				agentEvalReply(w, "", agentEvalTool("a", "search", `{"query":"A","kind":"entity","limit":1}`),
					agentEvalTool("b", "search", `{"query":"B","kind":"entity","limit":1}`))
				return
			}
			var a, b bool
			for _, m := range req.Messages {
				if m.Role == "tool" {
					a = a || strings.Contains(m.Content, "Vector-A")
					b = b || strings.Contains(m.Content, "Vector-B")
				}
			}
			if a && b {
				agentEvalReply(w, "Both vector hits")
			} else {
				agentEvalReply(w, "Keyword fallback used")
			}
		})
		defer srv.Close()
		f, opt, cfg := paidEvalFixture(t, srv.URL, false, "10", paidEvalQuestion("one", false))
		cfg.Agent.TimeoutS = 3
		cfg.Embedder = config.EmbedderConfig{Enabled: true, Provider: "openai", BaseURL: es.URL}
		if !flagged {
			opt.stopFile = ""
		}
		var stderr bytes.Buffer
		if got := runEvalAgentWithGraph(t.Context(), opt, cfg, &stderr, evalSafetyNoGraph, agent.WithEvalStore(paidEvalVectorStore{})); got != 0 {
			t.Fatalf("exit=%d stderr=%s", got, &stderr)
		}
		ans, _ := agentEvalRows(t, f, 1)[0]["answer"].(string)
		return ans
	}
	plain, flagged := run(false), run(true)
	if plain != "Both vector hits" || flagged != plain {
		t.Fatalf("unflagged=%q, flagged=%q; same provider and two parallel 900ms query embeddings", plain, flagged)
	}
}

func TestEvalAgentCanceledPaidAttemptIsPending(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	srv, script := startAgentEvalProvider(t, func(w http.ResponseWriter, n int, _ agentEvalWireRequest) {
		if n == 1 {
			cancel()
			return
		}
		agentEvalReply(w, "Fixture reply.")
	})
	f, opt, cfg := paidEvalFixture(t, srv.URL, false, "10", paidEvalQuestion("one", false), paidEvalQuestion("two", false))
	var stderr bytes.Buffer
	if code := runEvalAgentWithGraph(ctx, opt, cfg, &stderr, evalSafetyNoGraph, agent.WithEvalStore(evalSafetyStore{})); code != 2 {
		t.Fatalf("canceled run exit=%d stderr=%s", code, &stderr)
	}
	rows := agentEvalRows(t, f, 1)
	if rows[0]["id"] != "one" || len(script.sent()) != 2 {
		t.Fatalf("canceled run lost the prefix: rows=%v calls=%d", rows, len(script.sent()))
	}
	if code := runEvalAgentWithGraph(t.Context(), opt, cfg, &stderr, evalSafetyNoGraph, agent.WithEvalStore(evalSafetyStore{})); code != 0 {
		t.Fatalf("resumed run exit=%d stderr=%s", code, &stderr)
	}
	rows = agentEvalRows(t, f, 2)
	if rows[1]["id"] != "two" || len(script.sent()) != 3 {
		t.Fatalf("resume did not retry the active question: rows=%v calls=%d", rows, len(script.sent()))
	}
}

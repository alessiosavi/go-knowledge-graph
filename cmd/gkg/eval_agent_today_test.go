package main

import (
	"bytes"
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/alessiosavi/go-knowledge-graph/internal/agent"
	"github.com/alessiosavi/go-knowledge-graph/internal/config"
	"github.com/alessiosavi/go-knowledge-graph/internal/graph"
)

type evalTodayStore struct{ evalResponsesStore }

const evalCourseTitle = "Fixture course on 1 March 2024"

func (evalTodayStore) GetProductWithMentions(_ context.Context, lookup graph.ProductLookup) (graph.ProductDetailWithMentions, graph.ProductMentionRead, error) {
	if lookup.ID != "course" || lookup.Domain != evalAnswerTestDomain {
		return graph.ProductDetailWithMentions{}, graph.ProductMentionRead{}, graph.ErrNotFound
	}
	product := graph.Product{ID: "course", ProductID: "fixture.invalid:course", Store: "fixture.invalid",
		Domain: evalAnswerTestDomain, Title: evalCourseTitle, Category: "Training courses"}
	return graph.ProductDetailWithMentions{ProductDetail: graph.ProductDetail{Product: product}}, graph.ProductMentionRead{}, nil
}

func (evalTodayStore) EventProducts(_ context.Context, ids []string) (map[string]graph.EventProduct, error) {
	if len(ids) == 1 && ids[0] == "course" {
		return map[string]graph.EventProduct{"course": {Title: evalCourseTitle}}, nil
	}
	return nil, nil
}

func TestEvalAgentRejectsInvalidToday(t *testing.T) {
	for _, value := range []string{"", "today", "2024-2-29", "2025-02-29", "2024-02-29T00:00:00Z"} {
		t.Run(value, func(t *testing.T) {
			var stderr bytes.Buffer
			code := runEvalAgent([]string{"--today", value}, &stderr)
			if code != 2 || !strings.Contains(stderr.String(), `invalid value "`+value+`" for flag -today`) {
				t.Fatalf("exit %d, stderr %q", code, &stderr)
			}
		})
	}
	var stderr bytes.Buffer
	if code := runEvalAgent([]string{"--today", "2024-02-29", "--help"}, &stderr); code != 0 {
		t.Fatalf("valid date: exit %d, stderr %q", code, &stderr)
	}
}

func TestEvalAgentTodayAcrossRoutes(t *testing.T) {
	const day = "2024-02-29"
	today, err := time.Parse(time.DateOnly, day)
	if err != nil {
		t.Fatal(err)
	}
	for _, route := range []string{evalAskRoute, evalResponsesRoute} {
		t.Run(route, func(t *testing.T) {
			provider, script := startAgentEvalProvider(t, func(w http.ResponseWriter, n int, _ agentEvalWireRequest) {
				if n%2 == 0 {
					agentEvalReply(w, "", agentEvalTool("read", "get_product", `{"id":"course"}`))
					return
				}
				agentEvalReply(w, "A fixture.")
			})
			dir := t.TempDir()
			f := agentEvalFixture{questions: filepath.Join(dir, "questions.jsonl"), out: filepath.Join(dir, "answers.jsonl"),
				ledger: filepath.Join(dir, "ledger.jsonl"), manifest: strings.Repeat("a", 64), runID: "fixture", allotment: "10"}
			f.setLedger(t, "DS", agentEvalTestModel)
			wantCalls := 2
			if route == evalAskRoute {
				question := agentEvalQuestion("text", false)
				question["domain"] = evalAnswerTestDomain
				writeJudgeEvalInput(t, f.questions, question)
			} else {
				writeJudgeEvalInput(t, f.questions, map[string]any{"id": "chain", "domain": evalAnswerTestDomain,
					"turns": []string{"Find a fixture.", "Continue.", "Continue again."}, "routes": []string{"responses", "ask", "responses"}})
				wantCalls = 6
			}
			cfg := config.Config{Agent: config.AgentConfig{Enabled: true, AnswerEnabled: true, AskView: true,
				Auth: config.AuthStatic, BaseURL: provider.URL, Model: agentEvalTestModel}}
			opt := evalAgentOptions{questions: f.questions, out: f.out, ledger: f.ledger, genesis: f.genesis,
				manifest: f.manifest, runID: f.runID, allotment: f.allotment, arm: "DS", family: "A", route: route,
				snapshotID: "fixture", today: &today}
			var stderr bytes.Buffer
			if code := runEvalAgentWithGraph(t.Context(), opt, cfg, &stderr, evalSafetyNoGraph, agent.WithEvalStore(evalTodayStore{})); code != 0 {
				t.Fatalf("exit %d: %s", code, &stderr)
			}
			sent := script.sent()
			if len(sent) != wantCalls {
				t.Fatalf("provider calls = %d, want %d", len(sent), wantCalls)
			}
			for i, req := range sent {
				system := req.Messages[0].Content
				if i%2 == 0 && strings.Contains(system, "- Today is ") {
					t.Errorf("request %d contains a date before opening the course", i+1)
				}
				if i%2 == 1 && !strings.Contains(system, "- Today is "+day+" (UTC).") {
					t.Errorf("request %d lost the fixed date after opening the course", i+1)
				}
				if i >= 2 && !strings.Contains(req.Messages[1].Content, "Conversation so far") {
					t.Errorf("request %d lost conversation history", i+1)
				}
			}
			hash := func() string {
				t.Helper()
				value, err := boundEvalAgentSettings(cfg, opt, nil, nil)
				if err != nil {
					t.Fatal(err)
				}
				return value
			}
			fixedHash := hash()
			next := today.AddDate(0, 0, 1)
			opt.today = &next
			nextHash := hash()
			opt.today = nil
			requestHash := hash()
			if fixedHash == nextHash || fixedHash == requestHash || nextHash == requestHash {
				t.Fatal("settings hash must distinguish fixed dates and the request clock")
			}
		})
	}
}

func TestEvalAgentTodayNeedsDatedPrompts(t *testing.T) {
	today := time.Date(2024, 2, 29, 0, 0, 0, 0, time.UTC)
	out := filepath.Join(t.TempDir(), "answers.jsonl")
	var stderr bytes.Buffer
	code := runEvalAgentWithGraph(t.Context(), evalAgentOptions{route: evalAskRoute, today: &today, out: out}, config.Config{}, &stderr, evalSafetyNoGraph)
	if code != 2 || !strings.Contains(stderr.String(), "GKG_AGENT_ASK_VIEW") {
		t.Fatalf("exit %d, stderr %q", code, &stderr)
	}
	if _, err := os.Stat(out); !os.IsNotExist(err) {
		t.Fatalf("output was created: %v", err)
	}
}

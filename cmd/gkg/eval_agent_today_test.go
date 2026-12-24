package main

import (
	"bytes"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/alessiosavi/go-knowledge-graph/internal/agent"
	"github.com/alessiosavi/go-knowledge-graph/internal/config"
)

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
			provider, script := startAgentEvalProvider(t, func(w http.ResponseWriter, _ int, _ agentEvalWireRequest) {
				agentEvalReply(w, "A fixture.")
			})
			dir := t.TempDir()
			f := agentEvalFixture{questions: filepath.Join(dir, "questions.jsonl"), out: filepath.Join(dir, "answers.jsonl"),
				ledger: filepath.Join(dir, "ledger.jsonl"), manifest: strings.Repeat("a", 64), runID: "fixture", allotment: "10"}
			f.setLedger(t, "DS", agentEvalTestModel)
			wantCalls := 1
			if route == evalAskRoute {
				writeJudgeEvalInput(t, f.questions, agentEvalQuestion("text", false))
			} else {
				writeJudgeEvalInput(t, f.questions, map[string]any{"id": "chain", "domain": evalAnswerTestDomain,
					"turns": []string{"Find a fixture.", "Continue.", "Continue again."}, "routes": []string{"responses", "ask", "responses"}})
				wantCalls = 3
			}
			cfg := config.Config{Agent: config.AgentConfig{Enabled: true, AnswerEnabled: true, AskView: true,
				Auth: config.AuthStatic, BaseURL: provider.URL, Model: agentEvalTestModel}}
			opt := evalAgentOptions{questions: f.questions, out: f.out, ledger: f.ledger, genesis: f.genesis,
				manifest: f.manifest, runID: f.runID, allotment: f.allotment, arm: "DS", family: "A", route: route,
				snapshotID: "fixture", today: &today}
			var stderr bytes.Buffer
			if code := runEvalAgentWithGraph(t.Context(), opt, cfg, &stderr, evalSafetyNoGraph, agent.WithEvalStore(evalSafetyStore{})); code != 0 {
				t.Fatalf("exit %d: %s", code, &stderr)
			}
			sent := script.sent()
			if len(sent) != wantCalls {
				t.Fatalf("provider calls = %d, want %d", len(sent), wantCalls)
			}
			for i, req := range sent {
				if !strings.Contains(req.Messages[0].Content, "- Today is "+day+" (UTC). In search hits and product records, ") {
					t.Errorf("request %d lost the fixed date", i+1)
				}
				if i > 0 && !strings.Contains(req.Messages[1].Content, "Conversation so far") {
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

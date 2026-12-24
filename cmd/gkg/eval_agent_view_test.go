package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/alessiosavi/go-knowledge-graph/internal/agent"
	"github.com/alessiosavi/go-knowledge-graph/internal/config"
	"github.com/alessiosavi/go-knowledge-graph/internal/evalgate"
	"github.com/alessiosavi/go-knowledge-graph/internal/llmusage"
)

func TestEvalAgentAskViewSettings(t *testing.T) {
	opt := evalAgentOptions{route: evalAskRoute, providerArm: "DS"}
	cfg := config.Config{}
	questions := []evalAgentQuestion{{id: "fixture", ask: agent.AskRequest{Question: "Fixture?"}}}
	hash := func() string {
		t.Helper()
		value, err := boundEvalAgentSettings(cfg, opt, questions, nil)
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
	off := hash()
	if off != "a44e8f5a49dbfdeb73807f8715718396d453006b8fca5beb6afaf796f1b93b27" {
		t.Errorf("legacy ask settings hash = %s", off)
	}
	cfg.Agent.AskView = true
	on := hash()
	if on == off {
		t.Error("the ask view did not change the settings hash")
	}
	cfg.Agent.MaxToolCalls = 1
	if hash() == on {
		t.Error("the shared total tool limit did not change the ask settings hash")
	}
	cfg.Agent.MaxToolCalls = 0
	opt.route = evalResponsesRoute
	opt.questions = filepath.Join(t.TempDir(), "questions.jsonl")
	read := func(routes string) {
		t.Helper()
		evalGateWrite(t, opt.questions, []byte(`{"id":"fixture","turns":["Fixture?","Next?"],"routes":`+routes+"}\n"))
		var err error
		questions, err = readEvalAgentQuestions(opt, cfg.Agent)
		if err != nil {
			t.Fatal(err)
		}
	}
	read(`["ask","responses"]`)
	first := hash()
	read(`["responses","ask"]`)
	if hash() == first {
		t.Error("the route order did not change the settings hash")
	}
}

func TestEvalAgentInvalidTurnRoutes(t *testing.T) {
	for _, test := range []struct {
		name, fields, route, want string
		view                      bool
	}{
		{"length", `"turns":["Fixture?"],"routes":["ask","responses"]`, "responses", "one entry per turn", true},
		{"empty", `"turns":["Fixture?"],"routes":[]`, "responses", "one entry per turn", true},
		{"null", `"turns":["Fixture?"],"routes":null`, "responses", "one entry per turn", true},
		{"name", `"turns":["Fixture?"],"routes":["other"]`, "responses", "ask or responses", true},
		{"missing turns", `"input":"Fixture?","routes":["ask"]`, "responses", "routes require turns", true},
		{"setting off", `"turns":["Fixture?"],"routes":["ask"]`, "responses", "GKG_AGENT_ASK_VIEW=true", false},
		{"wrong base", `"turns":["Fixture?"],"routes":["ask"]`, "ask", "routes require --route responses", true},
	} {
		t.Run(test.name, func(t *testing.T) {
			file := filepath.Join(t.TempDir(), "questions.jsonl")
			evalGateWrite(t, file, []byte(`{"id":"fixture",`+test.fields+"}\n"))
			if _, err := readEvalAgentQuestions(evalAgentOptions{route: test.route, questions: file}, config.AgentConfig{AskView: test.view}); err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("read error = %v, want %q", err, test.want)
			}
		})
	}
}

type evalMixedViewStore struct{ evalResponsesStore }

func (evalMixedViewStore) DomainStores(context.Context, string) (bool, []string, error) {
	return true, []string{"fixture.invalid"}, nil
}

func TestEvalAgentMixedViewChain(t *testing.T) {
	const product = "fixture.invalid:given"
	routes := []string{"ask", "responses", "ask"}
	// WebUI clips the second reply to 1,000 characters in the third request.
	replies := []string{"First text [[fixture.invalid:hidden]].", strings.Repeat("x", 1100), "Final text."}
	turns := []string{"First?", "Second?", "Third?"}
	for _, prefix := range []int{1, 2} {
		t.Run(fmt.Sprint(prefix), func(t *testing.T) {
			provider, script := startAgentEvalProvider(t, func(w http.ResponseWriter, n int, _ agentEvalWireRequest) {
				agentEvalReply(w, replies[n])
			})
			cfg := config.Config{Agent: config.AgentConfig{Enabled: true, AnswerEnabled: true, AskView: true, BaseURL: provider.URL, ReasoningEfforts: []string{"low"}}}
			dir := t.TempDir()
			opt := evalAgentOptions{route: evalResponsesRoute, questions: filepath.Join(dir, "questions"), out: filepath.Join(dir, "answers"), arm: "DS", manifest: "fixture", snapshotID: "fixture", runID: "fixture", historyProfile: evalgate.HistoryWebUI}
			writeJudgeEvalInput(t, opt.questions, map[string]any{"id": "chain", "domain": evalAnswerTestDomain, "turns": turns, "routes": routes,
				"context": map[string]any{"product_ids": []string{product}}, "generation": map[string]any{"reasoning_effort": "low"},
				"instructions": "Use synthetic examples.", "instructions_mode": "replace"})
			questions, err := readEvalAgentQuestions(opt, cfg.Agent)
			if err != nil {
				t.Fatal(err)
			}
			q := questions[0]
			server := agent.NewEvalServer(cfg, nil, nil, agent.WithEvalStore(evalMixedViewStore{}))
			history := [][]agent.HistoryTurn{nil,
				{{Role: "user", Text: turns[0]}, {Role: "assistant", Text: "First text."}},
				{{Role: "user", Text: turns[0]}, {Role: "assistant", Text: "First text."}, {Role: "user", Text: turns[1]}, {Role: "assistant", Text: replies[1][:1000]}},
			}
			sent := 0
			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				i := sent
				sent++
				raw, err := io.ReadAll(r.Body)
				if err != nil {
					t.Fatal(err)
				}
				var body struct {
					Question, Input, Domain, Instructions string
					InstructionsMode                      string `json:"instructions_mode"`
					Generation                            struct {
						Effort string `json:"reasoning_effort"`
					}
					Context agent.AnswerContext
				}
				if err := json.Unmarshal(raw, &body); err != nil {
					t.Fatal(err)
				}
				if r.URL.Path != "/v1/agent/"+routes[i] || body.Domain != evalAnswerTestDomain || body.Instructions != "Use synthetic examples." ||
					body.InstructionsMode != "replace" || body.Generation.Effort != "low" || !slices.Equal(body.Context.ProductIDs, []string{product}) ||
					!slices.Equal(body.Context.History, history[i]) {
					t.Fatalf("turn %d sent %s %s", i+1, r.URL.Path, raw)
				}
				r.Body = io.NopCloser(bytes.NewReader(raw))
				if routes[i] == "ask" {
					if body.Question != turns[i] || body.Input != "" {
						t.Fatalf("text turn %d: %s", i+1, raw)
					}
					server.AskHandler().ServeHTTP(w, r)
				} else {
					if body.Input != turns[i] || body.Question != "" {
						t.Fatalf("structured turn %d: %s", i+1, raw)
					}
					server.ResponsesHandler().ServeHTTP(w, r)
				}
			})
			metadata := evalAgentMetadata{Arm: opt.arm, Model: "fixture", Manifest: opt.manifest, SnapshotID: opt.snapshotID, RunID: opt.runID}
			out, err := createEvalOutput(opt.out)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = out.Close() }()
			execute := func(ctx context.Context, after func(evalAgentStructuredAnswer)) error {
				enc := json.NewEncoder(out)
				return runEvalAgentChain(ctx, handler, nil, q, metadata, opt.historyProfile, ctx.Err, func(row evalAgentStructuredAnswer) error {
					if err := appendEvalAgentAttempt(out, enc, row, nil); err != nil {
						return err
					}
					after(row)
					return nil
				}, false)
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if err := execute(ctx, func(row evalAgentStructuredAnswer) {
				if row.Turn == prefix {
					cancel()
				}
			}); !errors.Is(err, context.Canceled) || sent != prefix {
				t.Fatalf("first run sent %d: %v", sent, err)
			}
			if err := out.Close(); err != nil {
				t.Fatal(err)
			}
			out, done, err := openEvalAgentResume(opt, metadata.Model)
			if err != nil {
				t.Fatal(err)
			}
			q.progress, err = resumeEvalAgentChain(q, done, opt.historyProfile)
			if err != nil || q.progress.next != prefix {
				t.Fatalf("resume: %d turns, %v", q.progress.next, err)
			}
			if err := execute(t.Context(), func(evalAgentStructuredAnswer) {}); err != nil {
				t.Fatal(err)
			}
			wrong := *done["chain#t1"]
			wrong.Route = evalResponsesRoute
			done["chain#t1"] = &wrong
			if _, err := resumeEvalAgentChain(q, done, opt.historyProfile); err == nil {
				t.Fatal("resume accepted a saved turn for the wrong route")
			}
			if sent != len(turns) || len(script.sent()) != len(turns) {
				t.Fatalf("sent %d handler requests, %d model requests", sent, len(script.sent()))
			}
			data, err := os.ReadFile(opt.out)
			if err != nil {
				t.Fatal(err)
			}
			for i, raw := range bytes.Split(bytes.TrimSpace(data), []byte("\n")) {
				row, err := evalgate.DecodeRow(raw)
				if err != nil || row.Error || row.Route != routes[i] {
					t.Fatalf("scorer turn %d: %+v, %v", i+1, row, err)
				}
				if i == 0 && (row.Response.OutputText != "First text." || len(row.Response.Products) != 0) {
					t.Fatalf("text scoring input = %+v", row.Response)
				}
			}
		})
	}
}

func TestEvalAgentAskViewRow(t *testing.T) {
	provider, _ := startAgentEvalProvider(t, func(w http.ResponseWriter, n int, _ agentEvalWireRequest) {
		if n == 0 {
			agentEvalReply(w, "", agentEvalTool("search", "search", `{"query":"fixture","kind":"entity","limit":1}`))
		} else {
			agentEvalReply(w, "A fixture [[fixture.invalid:hidden]].")
		}
	})
	dir := t.TempDir()
	fixture := agentEvalFixture{questions: filepath.Join(dir, "questions.jsonl"), out: filepath.Join(dir, "answers.jsonl"),
		ledger: filepath.Join(dir, "ledger.jsonl"), manifest: strings.Repeat("a", 64), runID: "agent-block", allotment: "10"}
	fixture.setLedger(t, "DS", agentEvalTestModel)
	writeJudgeEvalInput(t, fixture.questions, agentEvalQuestion("text", false))
	cfg := config.Config{Agent: config.AgentConfig{Enabled: true, AskView: true, Auth: config.AuthStatic, BaseURL: provider.URL, Model: agentEvalTestModel}}
	opt := evalAgentOptions{questions: fixture.questions, out: fixture.out, ledger: fixture.ledger, genesis: fixture.genesis,
		manifest: fixture.manifest, runID: fixture.runID, allotment: fixture.allotment, arm: "DS", family: "A", route: evalAskRoute}
	var stderr bytes.Buffer
	if code := runEvalAgentWithGraph(t.Context(), opt, cfg, &stderr, evalSafetyNoGraph, agent.WithEvalStore(evalSafetyStore{})); code != 0 {
		t.Fatalf("exit %d: %s", code, &stderr)
	}
	raw, err := os.ReadFile(opt.out)
	if err != nil {
		t.Fatal(err)
	}
	var row struct {
		Answer       string
		Steps        int
		SettingsHash string `json:"settings_hash"`
		Evidence     []agent.EvalEvidence
		SearchLegs   []map[string]int `json:"search_legs"`
		Calls        []llmusage.Call
	}
	if err := json.Unmarshal(raw, &row); err != nil {
		t.Fatal(err)
	}
	if row.Answer != "A fixture." || row.Steps != 1 || len(row.SettingsHash) != 64 ||
		len(row.Evidence) != 1 || row.Evidence[0].Tool != "search" || !strings.Contains(row.Evidence[0].Visible, "Fixture keyword") ||
		len(row.SearchLegs) != 1 || len(row.Calls) != 2 {
		t.Fatalf("text eval output = %s", raw)
	}
}

type evalBrokenBindingStore struct{ evalResponsesStore }

func (evalBrokenBindingStore) DomainStores(context.Context, string) (bool, []string, error) {
	return false, nil, errors.New("simulated graph read failure")
}

// A stock sentence or an answer without its shop data must not count as an answer.
func TestEvalTextFailureRows(t *testing.T) {
	for _, problem := range []string{"blank", "only a marker", "final-404", "graph"} {
		for _, mode := range []string{"chain", "standalone-json", "standalone-stream"} {
			t.Run(problem+"/"+mode, func(t *testing.T) {
				provider, script := startAgentEvalProvider(t, func(w http.ResponseWriter, n int, req agentEvalWireRequest) {
					switch problem {
					case "blank":
						if req.Stream {
							agentEvalStream(w, `{"choices":[{"index":0,"delta":{"content":"   "}}]}`)
						} else {
							agentEvalReply(w, "   ")
						}
					case "only a marker":
						if req.Stream {
							agentEvalStream(w, `{"choices":[{"index":0,"delta":{"content":"[[fixture.invalid:hidden]]"}}]}`)
						} else {
							agentEvalReply(w, "[[fixture.invalid:hidden]]")
						}
					case "final-404":
						if n == 0 {
							if req.Stream {
								agentEvalStream(w, strings.Replace(agentEvalStreamTool, "cypher", "unknown", 1))
							} else {
								agentEvalReply(w, "", agentEvalTool("id", "unknown", "{}"))
							}
						} else {
							w.WriteHeader(http.StatusNotFound) // not retried
						}
					case "graph":
						if req.Stream {
							agentEvalStream(w, agentEvalStreamAnswer)
						} else {
							agentEvalReply(w, "Ungrounded fixture.")
						}
					}
				})
				cfg := config.Config{Agent: config.AgentConfig{
					Enabled: true, AnswerEnabled: true, AskView: true, BaseURL: provider.URL,
					MaxSteps: 1, Stream: mode == "standalone-stream",
				}}
				option := agent.WithEvalStore(evalResponsesStore{})
				if problem == "graph" {
					option = agent.WithEvalStore(evalBrokenBindingStore{})
				}
				server := agent.NewEvalServer(cfg, nil, nil, option)
				if mode != "chain" {
					question := evalAgentQuestion{id: "probe", ask: agent.AskRequest{Question: "Read a fixture.", Domain: evalAnswerTestDomain}, sse: cfg.Agent.Stream}
					row, _ := evalAgentAskRow(t.Context(), server, new(llmusage.Transport), question, evalAgentMetadata{}, true)
					if row.ErrorClass == nil {
						t.Errorf("successful row answer=%q, sse=%+v, provider calls=%d", row.Answer, row.SSE, len(script.sent()))
					}
					return
				}
				q := evalAgentQuestion{id: "probe", answer: []byte(`{"domain":"eval-agent-answer","store":false,"include":["all"]}`),
					turns: []string{"Read a fixture.", "Continue."}, routes: []string{evalAskRoute, evalResponsesRoute}}
				var rows []evalAgentStructuredAnswer
				err := runEvalAgentChain(t.Context(), evalAgentChainHandler(server, q), nil, q,
					evalAgentMetadata{}, evalgate.HistoryCommerce, func() error { return nil },
					func(row evalAgentStructuredAnswer) error { rows = append(rows, row); return nil }, false)
				if err != nil || len(rows) != 2 {
					t.Fatalf("rows=%d err=%v", len(rows), err)
				}
				raw, err := json.Marshal(rows[0])
				if err != nil {
					t.Fatal(err)
				}
				scored, err := evalgate.DecodeRow(raw)
				if err != nil || !scored.Error || rows[0].Status != "failed" || rows[1].ErrorClass != evalgate.PriorTurnFailed {
					t.Errorf("first row HTTP=%d status=%q error=%q scorer_error=%t decode_error=%v text=%q; next error=%q; calls=%d",
						rows[0].HTTPStatus, rows[0].Status, rows[0].ErrorClass, scored.Error, err, scored.Response.OutputText, rows[1].ErrorClass, len(script.sent()))
				}
			})
		}
	}
}

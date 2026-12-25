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

func TestEvalAgentUnchainedByteGolden(t *testing.T) {
	path := filepath.Join(t.TempDir(), "questions.jsonl")
	evalGateWrite(t, path, []byte(`{"id":"fixed", "input": "Fixture", "domain":"synthetic", "include": ["usage"], "store":false, "context":{"history":[{"role":"user","text":"Earlier fixture"}]}}`+"\n"))
	opt := evalAgentOptions{route: evalResponsesRoute, questions: path, providerArm: "DS"}
	questions, err := readEvalAgentQuestions(opt, config.AgentConfig{})
	if err != nil || len(questions) != 1 {
		t.Fatalf("read: %v, %v", questions, err)
	}
	hash, err := boundEvalAgentSettings(config.Config{}, opt, questions, nil)
	if err != nil {
		t.Fatal(err)
	}
	reply := `{"contract":"gkg-answer/2","status":"completed","output_text":"Synthetic reply."}`
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}
		want := `{"input":"Fixture","domain":"synthetic","include":["usage"],"store":false,"context":{"history":[{"role":"user","text":"Earlier fixture"}]}}`
		if string(raw) != want || r.Method != "POST" || r.URL.Path != "/v1/agent/responses" {
			t.Errorf("request = %s %s %s", r.Method, r.URL.Path, raw)
		}
		io.WriteString(w, reply)
	})
	engine := agent.EngineForConfig(config.Config{})
	engineJSON, err := json.Marshal(engine)
	if err != nil {
		t.Fatal(err)
	}
	row, err := evalAgentAnswerRow(t.Context(), h, nil, questions[0], evalAgentMetadata{
		ID: "fixed", Arm: "DS", Model: "fixture-model", Manifest: "manifest", SnapshotID: "snapshot", SettingsHash: hash, Engine: engine,
	})
	if err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	if err := json.NewEncoder(&output).Encode(row); err != nil {
		t.Fatal(err)
	}
	// Build metadata and elapsed time depend on the test invocation.
	want := fmt.Sprintf(`{"id":"fixed","arm":"DS","model":"fixture-model","manifest":"manifest","snapshot_id":"snapshot","settings_hash":"dcd6033221a9ef5851760c43d0a39cafcd3774b069ef876618cbe57db9281dbe","engine":%s,"counts":{"first_search":"none","searches":0,"listed_products":0,"listed_passages":0,"listed_other":0,"listed_unopenable":0,"product_searches_without_title_match":0,"product_search_errors":0,"opened_products":0,"opened_passages":0,"withheld_event_cards":0,"withheld_unopened_cards":0,"dropped_markers":0,"unknown_tools":0,"tool_errors":0,"refused_tools":0},"route":"responses","http_status":200,"response":%s,"pre_cleaning_reply":"","visible_evidence":[],"ms":%d,"calls":null,"search_legs":[]}`+"\n", engineJSON, reply, row.MS)
	if output.String() != want {
		t.Fatalf("output = %s\nwant %s", &output, want)
	}
}

func TestEvalAgentChainedQuestionRows(t *testing.T) {
	path := filepath.Join(t.TempDir(), "questions.jsonl")
	evalGateWrite(t, path, []byte(`{"id":"chain","domain":"fixture","turns":["First fixture","Second fixture"]}
{"id":"chain#t2","domain":"fixture","input":"Collision"}
`))
	opt := evalAgentOptions{route: evalResponsesRoute, questions: path}
	if _, err := readEvalAgentQuestions(opt, config.AgentConfig{}); err == nil || !strings.Contains(err.Error(), "duplicate") {
		t.Fatalf("expected generated ID collision, got %v", err)
	}
}

func TestEvalGateChainRejectsConflictingQuestionFields(t *testing.T) {
	for _, tc := range []struct{ field, extra, reason string }{
		{"input", `"input":null`, "turns cannot be combined with input"},
		{"question", `"question":""`, "turns cannot be combined with question"},
		{"previous_response_id", `"previous_response_id":"saved"`, "turns cannot be combined with previous_response_id"},
		{"context.history", `"context":{"history":[]}`, "turns cannot be combined with context.history"},
		{"context", `"context":null`, "chain context must be an object"},
	} {
		t.Run(tc.field, func(t *testing.T) {
			f := newEvalGateFiles(t)
			name := "other.jsonl"
			path := filepath.Join(f.root, name)
			questions := []byte(`{"id":"o1","domain":"fixture","turns":["First","Second"],` + tc.extra + "}\n")
			evalGateWrite(t, path, questions)
			f.edit(t, f.manifest, func(m map[string]any) {
				m["files"].(map[string]any)[name] = evalGateDigest(questions)
			})

			opt := evalAgentOptions{route: evalResponsesRoute, questions: path}
			if _, err := readEvalAgentQuestions(opt, config.AgentConfig{}); err == nil || !strings.Contains(err.Error(), tc.reason) {
				t.Fatalf("runner error = %v, want %q", err, tc.reason)
			}
			verdict, _ := evalgate.ScoreRun(f.manifest, f.run)
			want := `questions in set "other": line 1: invalid question: ` + tc.reason
			if verdict.Status != evalgate.Incomplete || !slices.ContainsFunc(verdict.Reasons, func(reason evalgate.Reason) bool {
				return reason.Rule == "validation" && reason.Message == want
			}) {
				t.Fatalf("gate verdict %s has reasons %+v, want %q", verdict.Status, verdict.Reasons, want)
			}
		})
	}
}

func TestEvalAgentChainedRowsScore(t *testing.T) {
	t.Run("responses", func(t *testing.T) { testEvalAgentChainedRowsScore(t, false) })
	t.Run("mixed", func(t *testing.T) { testEvalAgentChainedRowsScore(t, true) })
}

func testEvalAgentChainedRowsScore(t *testing.T, mixed bool) {
	fixture := newEvalGateFiles(t)
	questions := []byte(`{"id":"o1","domain":"fixture","turns":["Initial fixture","Follow-up fixture","Third fixture","Final fixture"]}` + "\n")
	if mixed {
		questions = bytes.Replace(questions, []byte("}"), []byte(`,"routes":["ask","responses","ask","responses"]}`), 1)
	}
	gold := []byte(`{"row_id":"o1#t4","absolute":true,"expect":"cards","alternatives":"any","min_distinct_eligible":1,"eligible_product_ids":["p1"]}` + "\n")
	rubrics := []byte(`{"set":"other","row_id":"o1#t1","rubric_id":"r1","text":"Synthetic rubric","absolute":false}` + "\n")
	for name, raw := range map[string][]byte{"other.jsonl": questions, "gold.jsonl": gold, "rubrics.jsonl": rubrics} {
		evalGateWrite(t, filepath.Join(fixture.root, name), raw)
		fixture.edit(t, fixture.manifest, func(m map[string]any) { m["files"].(map[string]any)[name] = evalGateDigest(raw) })
	}
	const reply = `{"contract":"gkg-answer/2","id":"fixture-result","status":"completed","domain":"fixture","output_text":"Sample.","products":[{"product_id":"p1","title":"Part A"}],"alternatives":[{"product_id":"p2","title":"Part B"}],"passages":[],"usage":` + gateTestUsage + `}`
	opt := evalAgentOptions{route: evalResponsesRoute, questions: filepath.Join(fixture.root, "other.jsonl")}
	selected, err := readEvalAgentQuestions(opt, config.AgentConfig{AskView: mixed})
	if err != nil || len(selected) != 1 {
		t.Fatalf("load scorer fixture: %v, %v", selected, err)
	}
	writeReceipts := func(fail bool) {
		t.Helper()
		for _, arm := range []string{"base", "candidate"} {
			for repeat := 1; repeat <= 2; repeat++ {
				inv := fmt.Sprintf("fixture-run-%s-other-%d-1", arm, repeat)
				path := filepath.Join(fixture.run, "outputs", inv+".jsonl")
				metadata := evalAgentMetadata{Arm: arm, Manifest: evalGateDigest(questions), SnapshotID: "fixture-run",
					SettingsHash: evalGateDigest([]byte(arm + "other")), RunID: inv}
				var output bytes.Buffer
				encoder := json.NewEncoder(&output)
				calls := 0
				handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					calls++
					if fail && arm == "candidate" && calls == 2 {
						w.WriteHeader(http.StatusBadGateway)
						io.WriteString(w, `{"error":"unavailable"}`)
						return
					}
					if r.URL.Path == evalAskPath {
						io.WriteString(w, `{"answer":"Fixture text reply.","steps":1,"evidence":[]}`)
					} else {
						io.WriteString(w, reply)
					}
				})
				err := runEvalAgentChain(t.Context(), handler, nil, selected[0], metadata, evalgate.HistoryCommerce,
					func() error { return nil }, func(row evalAgentStructuredAnswer) error { return encoder.Encode(row) }, false)
				if err != nil {
					t.Fatal(err)
				}
				evalGateWrite(t, path, output.Bytes())
				fixture.edit(t, filepath.Join(fixture.run, "receipts", inv+".json"), func(r map[string]any) {
					r["questions_sha256"], r["output_sha256"], r["rows_written"] = evalGateDigest(questions), evalGateDigest(output.Bytes()), 4
					r["history_profile"] = evalgate.HistoryCommerce
				})
			}
		}
	}
	writeReceipts(false)
	fixture.score(t, "NEEDS-LABELS")
	code, blind, stderr := fixture.invoke(t, "labels", "export", "--manifest", fixture.manifest, "--run", fixture.run)
	if code != 0 || !strings.Contains(blind, "Follow-up fixture") || !strings.Contains(blind, "Synthetic rubric") {
		t.Fatalf("judge export = (%d, %q, %q)", code, blind, stderr)
	}
	if mixed && !strings.Contains(blind, "Fixture text reply.") {
		t.Fatalf("judge export omitted the mixed chain text: %s", blind)
	}
	importEvalGateVotes(t, fixture, blind)
	fixture.out = filepath.Join(fixture.root, "pass")
	fixture.score(t, "PASS")
	writeReceipts(true)
	fixture.out = filepath.Join(fixture.root, "fail")
	report := fixture.score(t, "FAIL")
	if reasons := evalGateJSON(t, report["reasons"]); !bytes.Contains(reasons, []byte(`"row_id":"o1#t4"`)) {
		t.Fatalf("no gold failure for the skipped turn: %s", reasons)
	}
}

type evalAgentHistoryGolden struct {
	Name                     string
	History, WebUI, Commerce []agent.HistoryTurn
}

func readEvalAgentHistoryGoldens(t *testing.T) []evalAgentHistoryGolden {
	t.Helper()
	var goldens []evalAgentHistoryGolden
	raw := evalGateRead(t, "testdata/eval-agent-chains/history.json")
	if err := json.Unmarshal(raw, &goldens); err != nil {
		t.Fatal(err)
	}
	return goldens
}

func TestEvalAgentHistoryProfileGoldens(t *testing.T) {
	for _, golden := range readEvalAgentHistoryGoldens(t) {
		for profile, expected := range map[string][]agent.HistoryTurn{
			evalgate.HistoryWebUI: golden.WebUI, evalgate.HistoryCommerce: golden.Commerce,
		} {
			t.Run(golden.Name+"/"+profile, func(t *testing.T) {
				var replay evalgate.ChainReplay
				for i := 0; i < len(golden.History); i += 2 {
					replay.Remember(profile, golden.History[i].Text, golden.History[i+1].Text)
				}
				window, _, err := replay.Window(profile)
				if err != nil || !slices.Equal(window, expected) {
					t.Fatalf("profile window differs from original client: got %d entries, want %d (%v)", len(window), len(expected), err)
				}
			})
		}
	}
}

func TestEvalAgentFourTurnChain(t *testing.T) {
	golden := readEvalAgentHistoryGoldens(t)[1]
	turns := []string{golden.History[0].Text, golden.History[2].Text, golden.History[4].Text, "Final fixture question."}
	replies := []string{golden.History[1].Text, golden.History[3].Text,
		golden.History[5].Text + "[[fixture.invalid:missing]]", "Synthetic final reply."}
	firstPair := golden.History[:2]
	for _, profile := range []string{evalgate.HistoryWebUI, evalgate.HistoryCommerce} {
		for _, resume := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/resume=%t", profile, resume), func(t *testing.T) {
				wantHistory := [][]agent.HistoryTurn{nil, firstPair, golden.History[2:4], golden.WebUI}
				if profile == evalgate.HistoryCommerce {
					wantHistory[2] = []agent.HistoryTurn{golden.History[0], golden.History[2]}
					wantHistory[3] = golden.Commerce
				}
				provider, script := startAgentEvalProvider(t, func(w http.ResponseWriter, n int, _ agentEvalWireRequest) {
					if n >= len(replies) {
						t.Errorf("unexpected provider call %d", n)
						w.WriteHeader(400)
						return
					}
					agentEvalReply(w, replies[n])
				})
				dir := t.TempDir()
				f := agentEvalFixture{questions: filepath.Join(dir, "questions.jsonl"), out: filepath.Join(dir, "answers.jsonl"),
					ledger: filepath.Join(dir, "ledger.jsonl"), manifest: strings.Repeat("a", 64),
					runID: "chain-fixture", allotment: "10"}
				f.setLedger(t, "DS", agentEvalTestModel)
				writeJudgeEvalInput(t, f.questions, map[string]any{
					"id": "chain", "domain": evalAnswerTestDomain, "turns": turns, "instructions": "Synthetic instruction.",
					"include": []string{"usage"}, "store": true,
				})
				cfg := config.Config{Agent: config.AgentConfig{
					Enabled: true, AnswerEnabled: true, Model: agentEvalTestModel, BaseURL: provider.URL,
					Auth: config.AuthStatic, APIKey: "fixture-key",
				}}
				opt := evalAgentOptions{route: evalResponsesRoute, questions: f.questions, snapshotID: f.runID,
					out: f.out, arm: "DS", providerArm: "DS", manifest: f.manifest, historyProfile: profile, runID: f.runID}
				questions, err := readEvalAgentQuestions(opt, cfg.Agent)
				if err != nil || len(questions) != 1 {
					t.Fatalf("load chain: %v, %v", questions, err)
				}
				q := questions[0]
				opt.settingsHash, err = boundEvalAgentSettings(cfg, opt, questions, nil)
				if err != nil {
					t.Fatal(err)
				}
				other := opt
				if profile == evalgate.HistoryWebUI {
					other.historyProfile = evalgate.HistoryCommerce
				} else {
					other.historyProfile = evalgate.HistoryWebUI
				}
				if changed, err := boundEvalAgentSettings(cfg, other, questions, nil); err != nil || changed == opt.settingsHash {
					t.Fatalf("history profile must bind the settings hash: %q, %v", changed, err)
				}

				ledger, err := llmusage.Open(llmusage.Run{
					Path: f.ledger, Genesis: f.genesis, Provider: "DS", Model: agentEvalTestModel,
					RunID: f.runID, Family: "A", Manifest: f.manifest, AllotmentUSD: f.allotment,
				})
				if err != nil {
					t.Fatal(err)
				}
				defer ledger.Close()
				transport, err := llmusage.NewTransport(ledger, strings.TrimPrefix(provider.URL, "http://"), llmusage.AskIDKey)
				if err != nil {
					t.Fatal(err)
				}
				defer transport.CloseIdleConnections()
				server := agent.NewEvalServer(cfg, nil, nil, agent.WithEvalStore(evalResponsesStore{}), agent.WithEvalTransport(transport, ledger.Check))
				requests := 0
				handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					i := requests
					requests++
					raw, err := io.ReadAll(r.Body)
					if err != nil {
						t.Fatal(err)
					}
					var body struct {
						Input, Domain, Instructions string
						Store                       *bool
						Include                     []string
						Context                     struct{ History []agent.HistoryTurn }
					}
					if err := json.Unmarshal(raw, &body); err != nil {
						t.Fatal(err)
					}
					if i >= len(turns) || r.Method != "POST" || r.URL.Path != "/v1/agent/responses" ||
						body.Input != turns[i] || body.Domain != evalAnswerTestDomain || body.Instructions != "Synthetic instruction." ||
						body.Store == nil || *body.Store || !slices.Equal(body.Include, []string{"all"}) ||
						!slices.Equal(body.Context.History, wantHistory[i]) {
						t.Fatalf("turn %d sent an unexpected %s %s request with %d history entries", i+1, r.Method, r.URL.Path, len(body.Context.History))
					}
					r.Body = io.NopCloser(bytes.NewReader(raw))
					server.ResponsesHandler().ServeHTTP(w, r)
				})

				out, err := createEvalOutput(f.out)
				if err != nil {
					t.Fatal(err)
				}
				engine := agent.EngineForConfig(cfg)
				opt.engineDigest = engine.Digest
				metadata := evalAgentMetadata{ID: q.id, Arm: opt.arm, Model: agentEvalTestModel, Manifest: f.manifest,
					SnapshotID: opt.snapshotID, SettingsHash: opt.settingsHash, RunID: opt.runID, Engine: engine}
				execute := func(ctx context.Context, out *os.File, after func(evalAgentStructuredAnswer)) error {
					enc := json.NewEncoder(out)
					return runEvalAgentChain(ctx, handler, transport, q, metadata, profile, func() error {
						return errors.Join(ledger.Check(), ctx.Err())
					}, func(row evalAgentStructuredAnswer) error {
						if err := appendEvalAgentAttempt(out, enc, row, nil); err != nil {
							return err
						}
						after(row)
						return nil
					}, false)
				}
				if resume {
					ctx, cancel := context.WithCancel(t.Context())
					err := execute(ctx, out, func(row evalAgentStructuredAnswer) {
						if row.Turn == 2 {
							cancel()
						}
					})
					cancel()
					if !errors.Is(err, context.Canceled) || requests != 2 {
						t.Fatalf("interrupt after turn 2: requests=%d error=%v", requests, err)
					}
					if err := out.Close(); err != nil {
						t.Fatal(err)
					}
					info, err := os.Stat(f.ledger)
					if err != nil {
						t.Fatal(err)
					}
					var done map[string]*evalgate.ChainRecord
					out, done, err = openEvalAgentResume(opt, agentEvalTestModel, info)
					if err != nil {
						t.Fatal(err)
					}
					q.progress, err = resumeEvalAgentChain(q, done, profile)
					if err != nil || q.progress.next != 2 {
						t.Fatalf("resume: %d turns, %v", q.progress.next, err)
					}
				}
				defer out.Close()
				if err := execute(t.Context(), out, func(evalAgentStructuredAnswer) {}); err != nil {
					t.Fatal(err)
				}
				if err := ledger.Complete(); err != nil {
					t.Fatal(err)
				}
				if requests != 4 || len(script.sent()) != 4 {
					t.Fatalf("Responses requests=%d, provider requests=%d", requests, len(script.sent()))
				}
				rows := agentEvalRows(t, f, 4)
				for i, row := range rows {
					id := fmt.Sprintf("chain#t%d", i+1)
					if row["id"] != id || row["input"] != turns[i] || row["turn"] != float64(i+1) || row["status"] != "completed" ||
						row["run_id"] != f.runID || row["history_profile"] != profile {
						t.Fatalf("wrong turn row: %v", row)
					}
					entries := row["history_window"].([]any)
					if len(entries) != len(wantHistory[i]) {
						t.Fatalf("wrong history length for %s", id)
					}
					for n, turn := range wantHistory[i] {
						entry := entries[n].(map[string]any)
						if len(entry) != 3 || entry["role"] != turn.Role ||
							entry["sha256"] != evalGateDigest([]byte(turn.Text)) || entry["bytes"] != float64(len(turn.Text)) {
							t.Fatalf("wrong history audit for %s: %v", id, entry)
						}
					}
				}
				if rows[2]["pre_cleaning_reply"] == golden.History[5].Text ||
					rows[2]["response"].(map[string]any)["output_text"] != golden.History[5].Text {
					t.Fatalf("fixture did not exercise cleaning: %v", rows[2])
				}
				var reserved []string
				for _, entry := range readJudgeEvalRows(t, f.ledger) {
					if entry["kind"] == "reserve" {
						reserved = append(reserved, entry["id"].(string))
					}
				}
				if !slices.Equal(reserved, []string{"chain#t1", "chain#t2", "chain#t3", "chain#t4"}) {
					t.Fatalf("metered IDs = %v", reserved)
				}
			})
		}
	}
}

func TestEvalAgentFailedChainStopsSending(t *testing.T) {
	for _, failure := range []struct {
		name, body, class string
		code              int
	}{
		{"http", `{"error":"unavailable"}`, "unavailable", http.StatusBadGateway},
		{"plain HTTP error", "unavailable", "http", http.StatusBadGateway},
		{"timeout", `{"error":"timeout"}`, "timeout", http.StatusGatewayTimeout},
		{"plain timeout", "timeout", "timeout", http.StatusGatewayTimeout},
		{"refusal", `{"contract":"gkg-answer/2","status":"failed","output_text":"","warnings":["no_answer"]}`, "no_answer", http.StatusOK},
		{"incomplete", `{"contract":"gkg-answer/2","status":"incomplete","output_text":"Partial fixture.","warnings":["truncated"]}`, "truncated", http.StatusOK},
	} {
		t.Run(failure.name, func(t *testing.T) {
			requests := 0
			handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				requests++
				if requests == 1 {
					io.WriteString(w, `{"contract":"gkg-answer/2","status":"completed","output_text":"Synthetic reply."}`)
					return
				}
				w.WriteHeader(failure.code)
				io.WriteString(w, failure.body)
			})
			q := evalAgentQuestion{id: "chain", answer: []byte(`{"domain":"fixture","store":false,"include":["all"]}`),
				turns: []string{"First", "Second", "Third", "Fourth"}}
			var rows []evalAgentStructuredAnswer
			err := runEvalAgentChain(t.Context(), handler, nil, q, evalAgentMetadata{}, evalgate.HistoryCommerce, func() error { return nil },
				func(row evalAgentStructuredAnswer) error {
					rows = append(rows, row)
					return nil
				}, false)
			if err != nil || requests != 2 || len(rows) != 4 {
				t.Fatalf("requests=%d rows=%d err=%v", requests, len(rows), err)
			}
			for i, reason := range []string{"", failure.class, "prior_turn_failed", "prior_turn_failed"} {
				row := rows[i]
				wantStatus := "completed"
				if i > 0 {
					wantStatus = "failed"
				}
				if row.ID != fmt.Sprintf("chain#t%d", i+1) || row.Turn != i+1 || row.Status != wantStatus ||
					row.Reason != reason || row.ErrorClass != reason {
					t.Fatalf("wrong row for turn %d: %+v, %+v", i+1, row, row.ChainTurn)
				}
				if row.Counts.FirstSearch != "none" {
					t.Errorf("turn %d: first_search = %q, want none", i+1, row.Counts.FirstSearch)
				}
				if i >= 2 && (len(row.HistoryWindow) != 0 || len(row.Calls) != 0 || row.HTTPStatus != 0) {
					t.Fatalf("unsent row has request evidence: %+v", row)
				}
			}
		})
	}
}

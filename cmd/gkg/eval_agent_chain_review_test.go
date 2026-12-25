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
	"strings"
	"testing"

	"github.com/alessiosavi/go-knowledge-graph/internal/agent"
	"github.com/alessiosavi/go-knowledge-graph/internal/config"
	"github.com/alessiosavi/go-knowledge-graph/internal/evalgate"
	"github.com/alessiosavi/go-knowledge-graph/internal/llmusage"
)

func TestReviewInterruptedChainRetainsRetryablePrefix(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	q := evalAgentQuestion{id: "chain", answer: []byte(`{"domain":"fixture","store":false,"include":["all"]}`),
		turns: []string{"First", "Second", "Third"}}
	var records []evalAgentStructuredAnswer
	requests := 0
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		if requests == 2 {
			cancel()
			<-r.Context().Done()
			w.WriteHeader(http.StatusGatewayTimeout)
			io.WriteString(w, `{"error":"timeout"}`)
			return
		}
		io.WriteString(w, `{"contract":"gkg-answer/2","status":"completed","output_text":"Earlier cleaned reply"}`)
	})
	err := runEvalAgentChain(ctx, handler, nil, q, evalAgentMetadata{}, evalgate.HistoryWebUI, ctx.Err,
		func(row evalAgentStructuredAnswer) error { records = append(records, row); return nil }, false)
	if !errors.Is(err, context.Canceled) || requests != 2 {
		t.Fatalf("requests=%d err=%v", requests, err)
	}
	done := map[string]*evalgate.ChainRecord{}
	actual := []string{}
	for _, row := range records {
		actual = append(actual, fmt.Sprintf("%s:%s:%s", row.ID, row.Status, row.Reason))
		raw, err := json.Marshal(row)
		if err != nil {
			t.Fatal(err)
		}
		var saved evalgate.ChainRecord
		if err := json.Unmarshal(raw, &saved); err != nil {
			t.Fatal(err)
		}
		done[row.ID] = &saved
	}
	progress, resumeErr := resumeEvalAgentChain(q, done, evalgate.HistoryWebUI)
	if resumeErr != nil || progress.next != 1 || progress.Failed {
		t.Fatalf("durable records=%v, resumed next index=%d failed=%t err=%v; want second turn pending", actual, progress.next, progress.Failed, resumeErr)
	}
	q.progress = progress
	var resumed []string
	err = runEvalAgentChain(t.Context(), handler, nil, q, evalAgentMetadata{}, evalgate.HistoryWebUI, func() error { return nil },
		func(row evalAgentStructuredAnswer) error {
			resumed = append(resumed, row.ID)
			return nil
		}, false)
	if err != nil || strings.Join(resumed, ",") != "chain#t2,chain#t3" {
		t.Fatalf("restart rows=%v error=%v", resumed, err)
	}
}

func reviewScoreFixture(t *testing.T, profile string, change func(arm string, repeat int, records []map[string]any) []map[string]any) gateTestFiles {
	t.Helper()
	f := newEvalGateFiles(t)
	questions := []byte("{\"id\":\"o1\",\"domain\":\"fixture\",\"turns\":[\"Find a lamp for reading\",\"Which of those would you choose?\"]}\n")
	gold := []byte("{\"row_id\":\"o1#t2\",\"absolute\":true,\"expect\":\"cards\",\"alternatives\":\"any\",\"min_distinct_eligible\":1,\"eligible_product_ids\":[\"p1\"]}\n")
	evalGateWrite(t, filepath.Join(f.root, "other.jsonl"), questions)
	evalGateWrite(t, filepath.Join(f.root, "gold.jsonl"), gold)
	f.edit(t, f.manifest, func(m map[string]any) {
		m["files"].(map[string]any)["other.jsonl"] = evalGateDigest(questions)
		m["files"].(map[string]any)["gold.jsonl"] = evalGateDigest(gold)
	})
	for _, arm := range []string{"base", "candidate"} {
		for repeat := 1; repeat <= 2; repeat++ {
			inv := fmt.Sprintf("fixture-run-%s-other-%d-1", arm, repeat)
			outputPath := filepath.Join(f.run, "outputs", inv+".jsonl")
			template := evalGateRead(t, outputPath)
			var records []map[string]any
			first := "Find a lamp for reading"
			reply := "Sample."
			for i, input := range []string{first, "Which of those would you choose?"} {
				row := evalGateObject(t, template)
				row["id"], row["manifest"], row["input"], row["turn"], row["status"] =
					fmt.Sprintf("o1#t%d", i+1), evalGateDigest(questions), input, i+1, "completed"
				row["run_id"], row["history_profile"] = inv, profile
				row["history_window"] = []map[string]any{}
				if i > 0 {
					row["history_window"] = []map[string]any{
						{"role": "user", "sha256": evalGateDigest([]byte(first)), "bytes": len(first)},
						{"role": "assistant", "sha256": evalGateDigest([]byte(reply)), "bytes": len(reply)},
					}
				}
				records = append(records, row)
			}
			records = change(arm, repeat, records)
			var output bytes.Buffer
			enc := json.NewEncoder(&output)
			for _, row := range records {
				if err := enc.Encode(row); err != nil {
					t.Fatal(err)
				}
			}
			evalGateWrite(t, outputPath, output.Bytes())
			f.edit(t, filepath.Join(f.run, "receipts", inv+".json"), func(r map[string]any) {
				r["questions_sha256"], r["output_sha256"], r["rows_written"] = evalGateDigest(questions), evalGateDigest(output.Bytes()), len(records)
				r["history_profile"] = profile
			})
		}
	}
	return f
}

func TestReviewChainScoreRejectsInvalidTurnEvidence(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func([]map[string]any)
	}{
		{"missing-metadata", func(rows []map[string]any) {
			for _, key := range []string{"turn", "input", "status", "history_window"} {
				delete(rows[1], key)
			}
		}},
		{"duplicated-ordinal-wrong-input", func(rows []map[string]any) {
			rows[1]["turn"] = 1
			rows[1]["input"] = rows[0]["input"]
		}},
		{"wrong-history", func(rows []map[string]any) {
			rows[1]["history_window"] = []any{}
		}},
		{"failed-with-completed-response", func(rows []map[string]any) {
			rows[1]["status"], rows[1]["reason"], rows[1]["error_class"] = "failed", "timeout", "timeout"
		}},
		{"skipped-without-prior-failure", func(rows []map[string]any) {
			rows[1]["status"], rows[1]["reason"], rows[1]["error_class"] = "failed", "prior_turn_failed", "prior_turn_failed"
			rows[1]["response"], rows[1]["http_status"], rows[1]["history_window"] = nil, 0, []any{}
		}},
		{"wrong-run-id", func(rows []map[string]any) { rows[1]["run_id"] = "other-repeat" }},
		{"wrong-profile", func(rows []map[string]any) { rows[1]["history_profile"] = "webui" }},
		{"null-history", func(rows []map[string]any) { rows[0]["history_window"] = nil }},
		{"wrong-history-hash", func(rows []map[string]any) {
			rows[1]["history_window"].([]map[string]any)[1]["sha256"] = strings.Repeat("a", 64)
		}},
		{"missing-byte-count-for-empty-text", func(rows []map[string]any) {
			rows[0]["response"].(map[string]any)["output_text"] = ""
			entry := rows[1]["history_window"].([]map[string]any)[1]
			entry["sha256"] = evalGateDigest(nil)
			delete(entry, "bytes")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := reviewScoreFixture(t, evalgate.HistoryCommerce, func(arm string, repeat int, records []map[string]any) []map[string]any {
				if arm == "candidate" && repeat == 1 {
					tc.mutate(records)
				}
				return records
			})
			f.score(t, "INCOMPLETE")
		})
	}
}

func TestReviewChainScoreRejectsInvalidTurnCardinality(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func([]map[string]any) []map[string]any
	}{
		{"missing", func(rows []map[string]any) []map[string]any { return rows[:1] }},
		{"duplicate-id", func(rows []map[string]any) []map[string]any { return append(rows, rows[1]) }},
		{"extra-id", func(rows []map[string]any) []map[string]any { rows[1]["id"] = "o1#t3"; return rows }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := reviewScoreFixture(t, evalgate.HistoryCommerce, func(arm string, repeat int, records []map[string]any) []map[string]any {
				if arm == "candidate" && repeat == 1 {
					return tc.mutate(records)
				}
				return records
			})
			f.score(t, "INCOMPLETE")
		})
	}
}

func TestReviewChainResumeRejectsOutputFromAnotherRunID(t *testing.T) {
	dir := t.TempDir()
	f := agentEvalFixture{questions: filepath.Join(dir, "questions.jsonl"), out: filepath.Join(dir, "answers.jsonl"),
		ledger: filepath.Join(dir, "ledger.jsonl"), manifest: strings.Repeat("a", 64),
		runID: "repeat-one", allotment: "10"}
	f.setLedger(t, "DS", agentEvalTestModel)
	cfg := config.Config{
		Memgraph: config.MemgraphConfig{URI: "invalid:"},
		Agent: config.AgentConfig{
			Enabled: true, AnswerEnabled: true, Model: agentEvalTestModel, BaseURL: "http://127.0.0.1:1",
			Auth: config.AuthStatic, APIKey: "fixture-key",
		},
	}
	writeJudgeEvalInput(t, f.questions, map[string]any{
		"id": "chain", "domain": evalAnswerTestDomain, "turns": []string{"First", "Second"},
	})
	opt := evalAgentOptions{route: evalResponsesRoute, questions: f.questions, snapshotID: "common-gate-run",
		out: f.out, arm: "DS", providerArm: "DS", manifest: f.manifest, historyProfile: evalgate.HistoryCommerce,
		runID: f.runID, family: "A", ledger: f.ledger, genesis: f.genesis, allotment: f.allotment}
	questions, err := readEvalAgentQuestions(opt, cfg.Agent)
	if err != nil {
		t.Fatal(err)
	}
	hash, err := boundEvalAgentSettings(cfg, opt, questions, nil)
	if err != nil {
		t.Fatal(err)
	}
	first, err := llmusage.Open(llmusage.Run{
		Path: opt.ledger, Genesis: opt.genesis, Provider: opt.providerArm, Model: agentEvalTestModel, RunID: opt.runID,
		Family: opt.family, Manifest: opt.manifest, AllotmentUSD: opt.allotment,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		io.WriteString(w, `{"contract":"gkg-answer/2","status":"completed","output_text":"Synthetic earlier answer."}`)
	})
	out, err := createEvalOutput(f.out)
	if err != nil {
		t.Fatal(err)
	}
	enc := json.NewEncoder(out)
	err = runEvalAgentChain(t.Context(), handler, nil, questions[0], evalAgentMetadata{
		Arm: opt.arm, Model: agentEvalTestModel, Manifest: opt.manifest, SnapshotID: opt.snapshotID, SettingsHash: hash, RunID: opt.runID, Engine: agent.EngineForConfig(cfg),
	}, opt.historyProfile, first.Check, func(row evalAgentStructuredAnswer) error {
		if row.ErrorClass != "" {
			t.Fatalf("first run returned %s for %s", row.ErrorClass, row.ID)
		}
		return appendEvalAgentAttempt(out, enc, row, nil)
	}, false)
	closeErr := out.Close()
	if err != nil || closeErr != nil {
		t.Fatalf("first output: %v %v", err, closeErr)
	}
	if err := first.Complete(); err != nil {
		t.Fatal(err)
	}
	opt.runID = "repeat-two"
	var stderr bytes.Buffer
	code := runEvalAgentRun(t.Context(), opt, cfg, &stderr)
	if code != 2 || !strings.Contains(stderr.String(), "answer invocation run id mismatch") {
		t.Fatalf("second run = %d, stderr=%q; want provenance error", code, stderr.String())
	}
	for _, entry := range readJudgeEvalRows(t, f.ledger) {
		if entry["run_id"] == opt.runID {
			t.Errorf("rejected run wrote ledger entry %v", entry["kind"])
		}
	}
}

func TestReviewUnchainedAskStillIgnoresUnknownKeys(t *testing.T) {
	path := filepath.Join(t.TempDir(), "questions.jsonl")
	if err := os.WriteFile(path, []byte(`{"id":"fixed","question":"Fixture","domain":"fixture","sse":false,"TURNS":"metadata"}`+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	questions, err := readEvalAgentQuestions(evalAgentOptions{route: evalAskRoute, questions: path}, config.AgentConfig{})
	if err != nil || len(questions) != 1 {
		t.Fatalf("legacy ask row with no turns property: rows=%d err=%v", len(questions), err)
	}
}

func TestReviewWebUIChainReplaysUsableIncompleteReply(t *testing.T) {
	q := evalAgentQuestion{id: "chain", answer: []byte(`{"domain":"fixture","store":false,"include":["all"]}`),
		turns: []string{"Find a lamp", "Which one?"}}
	requests := 0
	var replay string
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		if requests == 1 {
			io.WriteString(w, `{"contract":"gkg-answer/2","status":"incomplete","output_text":"Partial result.","warnings":["truncated"]}`)
			return
		}
		var body struct {
			Context struct {
				History []struct{ Role, Text string }
			}
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		if len(body.Context.History) == 2 {
			replay = body.Context.History[1].Text
		}
		io.WriteString(w, `{"contract":"gkg-answer/2","status":"completed","output_text":"Synthetic reply."}`)
	})
	var outcomes []string
	err := runEvalAgentChain(t.Context(), h, nil, q, evalAgentMetadata{}, evalgate.HistoryWebUI,
		func() error { return nil }, func(row evalAgentStructuredAnswer) error {
			outcomes = append(outcomes, row.Status+":"+row.Reason+":"+row.ErrorClass)
			return nil
		}, false)
	if err != nil || requests != 2 || replay != "Partial result." || strings.Join(outcomes, ",") != "incomplete:truncated:truncated,completed::" {
		t.Errorf("webui requests=%d outcomes=%v replay=%q err=%v; want second request with partial reply", requests, outcomes, replay, err)
	}
}

func TestReviewChainRubricSeesRelevantConversation(t *testing.T) {
	fixture := reviewScoreFixture(t, evalgate.HistoryCommerce, func(_ string, _ int, records []map[string]any) []map[string]any { return records })
	rubrics := []byte("{\"set\":\"other\",\"row_id\":\"o1#t2\",\"rubric_id\":\"chain\",\"text\":\"Does it recommend a product from the conversation?\",\"absolute\":true}\n")
	evalGateWrite(t, filepath.Join(fixture.root, "rubrics.jsonl"), rubrics)
	fixture.edit(t, fixture.manifest, func(m map[string]any) {
		m["files"].(map[string]any)["rubrics.jsonl"] = evalGateDigest(rubrics)
	})
	code, blind, stderr := fixture.invoke(t, "labels", "export", "--manifest", fixture.manifest, "--run", fixture.run)
	if code != 0 {
		t.Fatalf("export = %d: %s", code, stderr)
	}
	var followup map[string]any
	for _, line := range strings.Split(strings.TrimSpace(blind), "\n") {
		item := evalGateObject(t, []byte(line))
		if item["kind"] == "rubric" && item["input"] == "Which of those would you choose?" {
			followup = item
			break
		}
	}
	if followup == nil {
		t.Fatal("missing follow-up rubric")
	}
	want := `[{"role":"user","text":"Find a lamp for reading"},{"role":"assistant","text":"Sample."}]`
	if string(evalGateJSON(t, followup["history"])) != want {
		t.Errorf("follow-up rubric export omits the prior question and reply: %s", evalGateJSON(t, followup))
	}

	importEvalGateVotes(t, fixture, blind)
	fixture.score(t, "PASS")
	const inv = "fixture-run-candidate-other-1-1"
	path := filepath.Join(fixture.run, "outputs", inv+".jsonl")
	rows := readJudgeEvalRows(t, path)
	reply := "Revised fixture reply."
	rows[0]["response"].(map[string]any)["output_text"] = reply
	entry := rows[1]["history_window"].([]any)[1].(map[string]any)
	entry["sha256"], entry["bytes"] = evalGateDigest([]byte(reply)), len(reply)
	var output bytes.Buffer
	enc := json.NewEncoder(&output)
	for _, row := range rows {
		if err := enc.Encode(row); err != nil {
			t.Fatal(err)
		}
	}
	evalGateWrite(t, path, output.Bytes())
	fixture.edit(t, filepath.Join(fixture.run, "receipts", inv+".json"), func(r map[string]any) {
		r["output_sha256"] = evalGateDigest(output.Bytes())
	})
	fixture.out = filepath.Join(fixture.root, "changed-history")
	report := fixture.score(t, "NEEDS-LABELS")
	if !bytes.Contains(evalGateJSON(t, report["reasons"]), []byte(`"rubric_id":"chain"`)) {
		t.Fatalf("changed history did not invalidate the follow-up label: %v", report["reasons"])
	}
}

func TestReviewChainScoreValidatesPartialReplyByProfile(t *testing.T) {
	for _, tc := range []struct{ profile, verdict string }{
		{evalgate.HistoryWebUI, "NEEDS-LABELS"},
		{evalgate.HistoryCommerce, "INCOMPLETE"},
	} {
		t.Run(tc.profile, func(t *testing.T) {
			f := reviewScoreFixture(t, tc.profile, func(_ string, _ int, records []map[string]any) []map[string]any {
				records[0]["status"], records[0]["reason"], records[0]["error_class"] = "incomplete", "truncated", "truncated"
				records[0]["response"].(map[string]any)["status"] = "incomplete"
				return records
			})
			f.score(t, tc.verdict)
		})
	}
}

func TestReviewUnchainedScoreIgnoresNonExactTurns(t *testing.T) {
	f := newEvalGateFiles(t)
	name := "other.jsonl"
	questions := []byte(`{"id":"o1","domain":"fixture","input":"Fixture","TURNS":"metadata"}` + "\n")
	evalGateWrite(t, filepath.Join(f.root, name), questions)
	f.edit(t, f.manifest, func(m map[string]any) {
		m["files"].(map[string]any)[name] = evalGateDigest(questions)
	})
	for _, arm := range []string{"base", "candidate"} {
		for repeat := 1; repeat <= 2; repeat++ {
			inv := fmt.Sprintf("fixture-run-%s-other-%d-1", arm, repeat)
			path := filepath.Join(f.run, "outputs", inv+".jsonl")
			output := evalGateObject(t, evalGateRead(t, path))
			output["manifest"] = evalGateDigest(questions)
			raw := evalGateJSON(t, output)
			evalGateWrite(t, path, raw)
			f.edit(t, filepath.Join(f.run, "receipts", inv+".json"), func(r map[string]any) {
				r["questions_sha256"], r["output_sha256"] = evalGateDigest(questions), evalGateDigest(raw)
			})
		}
	}
	f.score(t, "NEEDS-LABELS")
}

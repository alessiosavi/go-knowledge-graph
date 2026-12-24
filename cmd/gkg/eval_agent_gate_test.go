package main

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/alessiosavi/go-knowledge-graph/internal/agent"
	"github.com/alessiosavi/go-knowledge-graph/internal/config"
	"github.com/alessiosavi/go-knowledge-graph/internal/reteval"
)

func TestEvalAgentFailedAnswerPersistsBeforeStop(t *testing.T) {
	for _, tc := range []struct {
		name, body, class string
		status            int
		wantStop          bool
	}{
		{"success", `{"contract":"gkg-answer/2","status":"completed"}`, "", 200, false},
		{"final_turn_failed", `{"contract":"gkg-answer/2","status":"failed","warnings":["final_turn_failed","budget_final"]}`, "final_turn_failed", 200, false},
		{"no_answer", `{"contract":"gkg-answer/2","status":"failed","warnings":["no_answer"]}`, "no_answer", 200, false},
		{"truncated", `{"contract":"gkg-answer/2","status":"incomplete","warnings":["truncated"]}`, "truncated", 200, false},
		{"incomplete", `{"contract":"gkg-answer/2","status":"incomplete","warnings":["budget_final"]}`, "incomplete", 200, false},
		{"budget_final_success", `{"contract":"gkg-answer/2","status":"completed","warnings":["budget_final"]}`, "", 200, false},
		{"http", `{"error":"invalid_request"}`, "invalid_request", 400, false},
		{"timeout", `{"error":"timeout"}`, "timeout", 504, false},
		{"unknown contract", `{"contract":"unknown","complete":true}`, "decode", 200, true},
		{"decode", `{"invalid":`, "decode", 200, true},
		{"empty", "", "decode", 200, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, err := os.Create(filepath.Join(t.TempDir(), "answers.jsonl"))
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			q := evalAgentQuestion{id: "attempt", answer: []byte(`{}`)}
			h := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			})
			row, stop := evalAgentAnswerRow(t.Context(), h, nil, q, evalAgentMetadata{ID: q.id})
			check := func() error { return errors.New("stop after started attempt") }
			if err := appendEvalAgentAttempt(f, json.NewEncoder(f), row, check); err == nil {
				t.Fatal("missing stop")
			}
			rows := readJudgeEvalRows(t, f.Name())
			if len(rows) != 1 || rows[0]["id"] != q.id || rows[0]["http_status"] != float64(tc.status) ||
				row.ErrorClass != tc.class || (tc.class != "" && rows[0]["error_class"] != tc.class) || (stop != nil) != tc.wantStop {
				t.Fatalf("rows=%v stop=%v", rows, stop)
			}
		})
	}
}

func TestEvalAgentHelp(t *testing.T) {
	var stderr strings.Builder
	if code := run([]string{"eval-agent", "--help"}, io.Discard, &stderr); code != 0 {
		t.Fatalf("exit %d, stderr %q, want help and exit 0", code, stderr.String())
	}
	for _, line := range []string{
		"usage: gkg eval-agent --questions A.jsonl --out answers.jsonl --arm DS|GM --manifest SHA --ledger L --ledger-genesis SHA --run-id R --allotment USD",
		"The structured responses route requires --snapshot.",
		"Question rows with turns require --route responses.",
	} {
		if !strings.Contains(stderr.String(), line) {
			t.Errorf("help missing %q", line)
		}
	}
}

func TestEvalAgentRejectsLegacyAnswerRoute(t *testing.T) {
	t.Setenv("GKG_CONFIG", filepath.Join(t.TempDir(), "missing.yaml"))
	var stderr strings.Builder
	args := []string{"eval-agent", "--route", "answer", "--questions", "A.jsonl", "--out", "answers.jsonl",
		"--arm", "DS", "--manifest", "SHA", "--ledger", "L", "--ledger-genesis", "SHA", "--run-id", "R", "--allotment", "1"}
	if code := run(args, io.Discard, &stderr); code != 2 || stderr.String() != "gkg eval-agent: --route answer was retired; use --route responses\n" {
		t.Fatalf("exit %d, stderr %q, want exit 2 with route migration guidance", code, stderr.String())
	}
}

func TestEvalAgentForwardsProductionAnswerFields(t *testing.T) {
	cfg := config.Config{}
	cfg.Agent.Enabled, cfg.Agent.AnswerEnabled = true, true
	handler := agent.NewServer(cfg, nil, nil).ResponsesHandler()
	const question = `"input":"What fits?","domain":"manuals"`
	opt := evalAgentOptions{route: evalResponsesRoute, questions: filepath.Join(t.TempDir(), "questions.jsonl")}
	read := func(t *testing.T, body string) []evalAgentQuestion {
		t.Helper()
		if err := os.WriteFile(opt.questions, []byte(`{"id":"one",`+body+"}\n"), 0600); err != nil {
			t.Fatal(err)
		}
		rows, err := readEvalAgentQuestions(opt, cfg.Agent)
		if err != nil {
			t.Fatal(err)
		}
		return rows
	}
	hash := func(rows []evalAgentQuestion) string {
		t.Helper()
		got, err := boundEvalAgentSettings(cfg, opt, rows, nil)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	one, two := read(t, question+`,"max_products":1`), read(t, question+`,"max_products":2`)
	if hash(one) == hash(two) {
		t.Error("changing max_products must invalidate resume")
	}
	for _, body := range []string{
		question + `,"max_products":0`,
		question + `,"max_products":null`,
		question + `,"max_products":"1"`,
		question + `,"generation":{"temperature":3}`,
		question + `,"generation":{"temperature":3},"reasoning_effort":"low"`,
		`"input":42,"domain":"manuals"`,
		`"input":42,"input":"What fits?","domain":"manuals"`,
	} {
		t.Run(body, func(t *testing.T) {
			direct := httptest.NewRecorder()
			handler.ServeHTTP(direct, httptest.NewRequest(http.MethodPost, "/v1/agent/responses", strings.NewReader("{"+body+"}")))
			row, err := evalAgentAnswerRow(t.Context(), handler, nil, read(t, body)[0], evalAgentMetadata{})
			if err != nil || direct.Code != http.StatusBadRequest || row.HTTPStatus != direct.Code || string(row.Response) != direct.Body.String() {
				t.Errorf("production returned HTTP %d %s, evaluator returned HTTP %d %s (%v)", direct.Code, direct.Body, row.HTTPStatus, row.Response, err)
			}
		})
	}
	for _, fields := range []string{
		question + `,"max_products":1`,
		question + `,"generation":{"reasoning_effort":"low"}`,
		question + `,"instructions":"Use metric units.","instructions_mode":"replace","max_tool_calls":1`,
	} {
		h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			got, err := io.ReadAll(r.Body)
			if want := "{" + fields + "}"; err != nil || string(got) != want || r.URL.Path != "/v1/agent/responses" {
				t.Errorf("handler received %s %s, want /v1/agent/responses %s (%v)", r.URL.Path, got, want, err)
			}
			_, _ = w.Write([]byte(`{"contract":"gkg-answer/2","status":"completed"}`))
		})
		if _, err := evalAgentAnswerRow(t.Context(), h, nil, read(t, fields)[0], evalAgentMetadata{}); err != nil {
			t.Fatal(err)
		}
	}
}

func TestEvalAgentManifestRequiresAllRows(t *testing.T) {
	m := reteval.Manifest{Rows: []reteval.ManifestRow{
		{ID: "one", Question: "What fits?", Domain: "manuals"},
		{ID: "two", Question: "Where is it?", Domain: "manuals"},
	}}
	q := evalAgentQuestion{id: "one", answer: []byte(`{"input":"What fits?","domain":"manuals"}`)}
	questions := []evalAgentQuestion{q}
	if _, err := selectEvalValidRows(questions, m, nil); err == nil || !strings.Contains(err.Error(), `missing answer question for expected manifest row "two"`) {
		t.Errorf("omitted manifest row was accepted or misdiagnosed: %v", err)
	}
	path := filepath.Join(t.TempDir(), "subset.json")
	if err := os.WriteFile(path, []byte(`["one"]`), 0600); err != nil {
		t.Fatal(err)
	}
	subset, err := loadEvalValidSubset(path)
	if err != nil {
		t.Fatal(err)
	}
	invalid := evalAgentQuestion{id: "excluded"}
	withExtras := append(questions, invalid)
	if rows, err := selectEvalValidRows(withExtras, m, subset); err != nil || len(rows) != 1 || rows[0].id != q.id ||
		string(rows[0].answer) != string(q.answer) {
		t.Fatalf("frozen subset was refused or changed: %v (%v)", rows, err)
	}
	for _, bad := range [][]string{{"one", "one"}, {"excluded"}, {"two"}} {
		if _, err := selectEvalValidRows(withExtras, m, bad); err == nil {
			t.Errorf("accepted an invalid or absent subset: %v", bad)
		}
	}
}

func TestEvalAgentManifestRejectsChangedRequest(t *testing.T) {
	m := reteval.Manifest{Rows: []reteval.ManifestRow{{ID: "one", Question: "What fits?", Domain: "manuals"}}}
	for _, test := range []struct{ field, body string }{
		{"question", `{"input":"Another question","domain":"manuals"}`},
		{"domain", `{"input":"What fits?","domain":"other"}`},
	} {
		q := evalAgentQuestion{id: "one", answer: []byte(test.body)}
		if _, err := selectEvalValidRows([]evalAgentQuestion{q}, m, nil); err == nil || !strings.Contains(err.Error(), test.field) {
			t.Errorf("changed %s was accepted or misdiagnosed: %v", test.field, err)
		}
	}
	m.Domain = "manuals" // A validation override is part of the frozen scope.
	q := evalAgentQuestion{id: "one", answer: []byte(`{"input":"What fits?","domain":"other"}`)}
	if _, err := selectEvalValidRows([]evalAgentQuestion{q}, m, nil); err == nil || !strings.Contains(err.Error(), "domain") {
		t.Errorf("domain override rewrote a mismatched request: %v", err)
	}
	m.Rows[0].Question = ""
	if _, err := selectEvalValidRows([]evalAgentQuestion{q}, m, nil); err == nil || !strings.Contains(err.Error(), "rerun eval-retrieval validate") {
		t.Errorf("old manifest was accepted or misdiagnosed: %v", err)
	}
}

func TestEvalAgentSettingsHashBindsAnswerInputs(t *testing.T) {
	cfg := config.Config{}
	opt := evalAgentOptions{route: evalResponsesRoute, providerArm: "DS", legs: map[string]bool{"chunk_dense": false}}
	questions := []evalAgentQuestion{{id: "row", answer: []byte(`{"input":"Where is it?"}`)}}
	base, err := boundEvalAgentSettings(cfg, opt, questions, nil)
	if err != nil {
		t.Fatal(err)
	}
	check := func(cfg config.Config, opt evalAgentOptions, questions []evalAgentQuestion) {
		t.Helper()
		if got, err := boundEvalAgentSettings(cfg, opt, questions, nil); err != nil || got == base {
			t.Fatalf("changed settings must change the hash: %q, %v", got, err)
		}
	}
	named := cfg
	named.Agent.AnswerNamedProducts = true
	check(named, opt, questions)
	exact := opt
	exact.exactScope = true
	check(cfg, exact, questions)
	dense := opt
	dense.legs = map[string]bool{"chunk_dense": true}
	check(cfg, dense, questions)
	ungrouped := opt
	ungrouped.legs = map[string]bool{"chunk_dense": false, "chunk_same_text": false}
	check(cfg, ungrouped, questions)
	grouped := opt
	grouped.legs = map[string]bool{"chunk_dense": false, "chunk_same_text": true}
	if explicit, err := boundEvalAgentSettings(cfg, grouped, questions, nil); err != nil || explicit != base {
		t.Fatalf("explicit grouping must match the default settings: %q, %v", explicit, err)
	}
	check(cfg, opt, []evalAgentQuestion{{id: "row", answer: []byte(`{"input":"What changed?"}`)}})
}

func TestEvalAgentResumeBinding(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "answers.jsonl")
	ledger := filepath.Join(dir, "ledger")
	if err := os.WriteFile(ledger, nil, 0600); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(ledger)
	if err != nil {
		t.Fatal(err)
	}
	writeJudgeEvalInput(t, path, map[string]any{
		"id": "row", "arm": "baseline", "model": "fixture", "manifest": "manifest",
		"route": "responses", "snapshot_id": "snap-a", "settings_hash": "hash-a",
	})
	opt := evalAgentOptions{out: path, arm: "baseline", manifest: "manifest", route: "responses", snapshotID: "snap-a", settingsHash: "hash-a"}
	for _, field := range []string{"snapshot", "arm", "settings", ""} {
		other := opt
		switch field {
		case "snapshot":
			other.snapshotID = "snap-b"
		case "arm":
			other.arm = "treatment"
		case "settings":
			other.settingsHash = "hash-b"
		}
		f, done, err := openEvalAgentResume(other, "fixture", info)
		if field == "" {
			if _, found := done["row"]; err != nil || !found {
				t.Fatalf("resume: %v, %v", done, err)
			}
			f.Close()
		} else if err == nil || !strings.Contains(err.Error(), field) {
			t.Fatalf("%s mismatch: %v", field, err)
		}
	}
}

func TestEvalAgentResponsesForwardsProductionFieldsAndPersistsAttempt(t *testing.T) {
	cfg := config.Config{}
	cfg.Agent.Enabled, cfg.Agent.AnswerEnabled = true, true
	const request = `{"input":42,"input":"What fits?","domain":"manuals","max_tool_calls":1}`
	dir := t.TempDir()
	opt := evalAgentOptions{route: "responses", questions: filepath.Join(dir, "questions.jsonl")}
	if err := os.WriteFile(opt.questions, []byte(`{"id":"one",`+request[1:]+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	questions, err := readEvalAgentQuestions(opt, cfg.Agent)
	if err != nil || len(questions) != 1 {
		t.Fatalf("read responses: %v", err)
	}
	q := questions[0]
	handler := newAPIServer(nil, cfg, nil, nil, nil, nil).Handler()
	direct := httptest.NewRecorder()
	handler.ServeHTTP(direct, httptest.NewRequest(http.MethodPost, "/v1/agent/responses", strings.NewReader(request)))
	row, err := evalAgentAnswerRow(t.Context(), handler, nil, q, evalAgentMetadata{ID: q.id})
	if err != nil || row.Route != "responses" || direct.Code != http.StatusBadRequest || row.HTTPStatus != direct.Code || string(row.Response) != direct.Body.String() {
		t.Fatalf("production returned %d %s, evaluator returned %+v (%v)", direct.Code, direct.Body, row, err)
	}
	file, err := os.Create(filepath.Join(dir, "attempts.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	stop := errors.New("stop after started Responses attempt")
	if err := appendEvalAgentAttempt(file, json.NewEncoder(file), row, func() error { return stop }); !errors.Is(err, stop) {
		t.Fatalf("append response attempt: %v", err)
	}
	if rows := readJudgeEvalRows(t, file.Name()); len(rows) != 1 || rows[0]["route"] != "responses" || rows[0]["error_class"] != "invalid_request" {
		t.Fatalf("persisted attempts = %v", rows)
	}
}

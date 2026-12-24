package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/alessiosavi/go-knowledge-graph/internal/agent"
	"github.com/alessiosavi/go-knowledge-graph/internal/config"
	"github.com/alessiosavi/go-knowledge-graph/internal/graph"
	"github.com/alessiosavi/go-knowledge-graph/internal/search"
)

const evalSafetyChild = "GKG_TEST_EVAL_SAFETY_CHILD"

func TestMain(m *testing.M) {
	// Never run the whole suite in a re-exec child.
	if name := os.Getenv(evalSafetyChild); name != "" {
		pattern := "-test.run=^TestEvalAgentSafety$/^" + name + "$"
		if name == "resume-fixture" {
			pattern = "-test.run=^TestEvalAgentResumeAfterStop$"
		}
		if len(os.Args) != 2 || os.Args[1] != pattern {
			os.Exit(2)
		}
	}
	os.Exit(m.Run())
}

type evalSafetyStore struct{ evalResponsesStore }

func (evalSafetyStore) EntityTextSearchIn(context.Context, string, graph.Scope, int) ([]graph.EntitySearchRow, error) {
	return []graph.EntitySearchRow{{ID: "fixture-entity", Name: "Fixture keyword"}}, nil
}

func (evalSafetyStore) EntityVectorEligible(context.Context, string) (bool, error) {
	return true, nil
}

func (evalSafetyStore) EntityVectorSearch(context.Context, []float64, int) ([]string, error) {
	return nil, nil
}

func evalSafetyNoGraph(context.Context, search.QueryEmbedder) (*graph.Store, func(), error) {
	return nil, func() {}, nil
}

func TestEvalAgentSafety(t *testing.T) {
	const searchTool = `{"query":"éx","kind":"entity","limit":1}`
	tests := []struct {
		name, route, source, stopID string
		reply                       []string
		embedProvider               string
		embedStatus, embedCount     int
		embedCalls, embedErrors     int
		wantCode, wantRows, llm     int
		existing                    string
	}{
		{name: "marker-write-failure", reply: []string{"429"}, source: "llm", stopID: "one", wantCode: 5, llm: 1},
		{name: "first", reply: []string{"429"}, source: "llm", stopID: "one", wantCode: 5, llm: 1},
		{name: "middle", reply: []string{"ok", "429", "ok"}, source: "llm", stopID: "two", wantCode: 5, wantRows: 1, llm: 2},
		{name: "tool-turn", reply: []string{"ok", "tool", "429"}, source: "llm", stopID: "two", wantCode: 5, wantRows: 1, llm: 3},
		{name: "stream", reply: []string{"stream-tool", "stream-429"}, source: "llm", stopID: "one", wantCode: 5, llm: 2},
		{name: "stream-body-limit", reply: []string{"stream-body-limit"}, source: "llm", stopID: "one", wantCode: 5, llm: 1},
		{name: "json-body-limit", reply: []string{"json-body-limit"}, source: "llm", stopID: "one", wantCode: 5, llm: 1},
		{name: "furls-body-limit", embedProvider: "furls", embedStatus: 200, embedCount: 1, reply: []string{"search"}, source: "embeddings", stopID: "one", wantCode: 5, llm: 1},
		{name: "budget-ask", reply: []string{"no-usage"}, wantCode: 4, wantRows: 1, llm: 1},
		{name: "budget-chain", route: "responses", reply: []string{"no-usage"}, wantCode: 4, wantRows: 1, llm: 1},
		{name: "output-limit", wantCode: 2},
		{name: "mixed-text-429", route: "responses", reply: []string{"ok", "429"}, source: "llm", stopID: "chain#t2", wantCode: 5, wantRows: 1, llm: 2},
		{name: "chain", route: "responses", reply: []string{"ok", "429"}, source: "llm", stopID: "chain#t2", wantCode: 5, wantRows: 1, llm: 2},
		{name: "retry-500", reply: []string{"500", "ok", "ok"}, wantRows: 2, llm: 3},
		{name: "unflagged-429", reply: []string{"429", "ok", "ok"}, wantRows: 2, llm: 3},
		{name: "openai-429", embedProvider: "openai", embedStatus: 429, embedCount: 1, reply: []string{"search"}, source: "embeddings", stopID: "one", wantCode: 5, llm: 1},
		{name: "furls-429", embedProvider: "furls", embedStatus: 429, embedCount: 1, reply: []string{"search"}, source: "embeddings", stopID: "one", wantCode: 5, llm: 1},
		{name: "ask-fallback", embedProvider: "openai", embedStatus: 500, embedCount: 1, embedCalls: 1, embedErrors: 1, reply: []string{"search", "ok", "ok"}, wantRows: 2, llm: 3},
		{name: "responses-fallback", route: "responses", embedProvider: "furls", embedStatus: 500, embedCount: 1, embedCalls: 1, embedErrors: 1, reply: []string{"search", "ok", "ok"}, wantRows: 2, llm: 3},
		{name: "exact-cap", embedProvider: "openai", embedStatus: 200, embedCount: 1, embedCalls: 1, reply: []string{"search", "ok", "search"}, wantCode: 4, wantRows: 1, llm: 3},
		{name: "prior-reservation", embedProvider: "furls", existing: "prior", reply: []string{"search"}, wantCode: 4, llm: 1},
		{name: "missing", embedProvider: "openai", wantCode: 2},
		{name: "corrupt", embedProvider: "furls", existing: "{truncated", wantCode: 2},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if os.Getenv(evalSafetyChild) == "" {
				cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestEvalAgentSafety$/^"+tc.name+"$")
				cmd.Env = append(os.Environ(), evalSafetyChild+"="+tc.name)
				if raw, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("child: %v\n%s", err, raw)
				}
				return
			}

			srv, script := startAgentEvalProvider(t, func(w http.ResponseWriter, n int, req agentEvalWireRequest) {
				if n >= len(tc.reply) {
					t.Errorf("unexpected LLM call %d", n)
					w.WriteHeader(400)
					return
				}
				switch tc.reply[n] {
				case "stream-body-limit":
					agentEvalStream(w, `{"error":{"code":429,"message":"synthetic rate limit"}}`)
				case "json-body-limit":
					w.Header().Set("Content-Type", "application/json")
					io.WriteString(w, `{"error":{"code":"rate_limit_exceeded","message":"synthetic rate limit"}}`)
				case "no-usage":
					io.WriteString(w, `{"choices":[{"message":{"content":"Fixture reply"}}]}`)
				case "429", "stream-429":
					if tc.reply[n] == "stream-429" && !req.Stream {
						t.Error("second stream attempt fell back to JSON")
					}
					w.Header().Set("Retry-After", "17")
					w.WriteHeader(429)
					io.WriteString(w, "synthetic provider body")
				case "500":
					w.WriteHeader(500)
				case "tool":
					agentEvalReply(w, "", agentEvalTool("t", "nonexistent", "{}"))
				case "stream-tool":
					if !req.Stream {
						t.Error("expected streamed tool call")
					}
					agentEvalStream(w, strings.Replace(agentEvalStreamTool, "cypher", "nonexistent", 1))
				case "search":
					agentEvalReply(w, "", agentEvalTool("t", "search", searchTool))
				case "ok":
					if tc.embedErrors > 0 && n == 1 && !strings.Contains(req.Messages[len(req.Messages)-1].Content, "Fixture keyword") {
						t.Error("failed embedding discarded the keyword hit")
					}
					agentEvalReply(w, "Fixture reply.")
				}
			})
			dir := t.TempDir()
			f := agentEvalFixture{questions: filepath.Join(dir, "questions.jsonl"), out: filepath.Join(dir, "answers.jsonl"),
				ledger: filepath.Join(dir, "llm.jsonl"), manifest: strings.Repeat("a", 64), runID: "safety", allotment: "10"}
			if strings.HasPrefix(tc.name, "budget-") {
				f.allotment = "1.1"
			}
			f.setLedger(t, "DS", agentEvalTestModel)
			cfg := config.Config{Agent: config.AgentConfig{Enabled: true, AnswerEnabled: true, BaseURL: srv.URL,
				Model: agentEvalTestModel, Auth: config.AuthStatic, APIKey: "fixture-key", Stream: strings.HasPrefix(tc.name, "stream"), MaxTokens: new(2048)}}
			opt := evalAgentOptions{route: tc.route, questions: f.questions, out: f.out, arm: "DS", family: "A",
				manifest: f.manifest, runID: f.runID, ledger: f.ledger, genesis: f.genesis, allotment: f.allotment,
				snapshotID: "synthetic", stopFile: filepath.Join(dir, "stop.json")}
			if tc.name == "marker-write-failure" {
				if os.Geteuid() == 0 {
					t.Skip("root can write to a read-only folder")
				}
				locked := filepath.Join(dir, "read-only")
				if err := os.Mkdir(locked, 0500); err != nil {
					t.Fatal(err)
				}
				opt.stopFile = filepath.Join(locked, "stop.json")
			}
			if tc.name == "unflagged-429" {
				opt.stopFile = ""
			}
			if tc.route == "responses" && tc.wantRows == 1 {
				question := map[string]any{"id": "chain", "domain": evalAnswerTestDomain,
					"turns": []string{"First", "Second", "Third"}}
				if tc.name == "mixed-text-429" {
					cfg.Agent.AskView = true
					question["routes"] = []string{"responses", "ask", "responses"}
				}
				writeJudgeEvalInput(t, f.questions, question)
			} else {
				var questions []map[string]any
				ids := []string{"one", "two"}
				if tc.name == "middle" {
					ids = append(ids, "three")
				}
				for _, id := range ids {
					q := agentEvalQuestion(id, cfg.Agent.Stream)
					if tc.route == "responses" {
						q = map[string]any{"id": id, "input": "Fixture question " + id}
					}
					q["domain"] = evalAnswerTestDomain
					questions = append(questions, q)
				}
				writeJudgeEvalInput(t, f.questions, questions...)
			}

			if tc.name == "output-limit" {
				cfg.Agent.MaxTokens = new(1_000_001)
			}
			var embeds atomic.Int32
			if tc.embedProvider != "" {
				es := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					embeds.Add(1)
					if tc.embedStatus != 200 {
						w.WriteHeader(tc.embedStatus)
						return
					}
					if tc.name == "furls-body-limit" {
						io.WriteString(w, `{"results":[{"error_code":"rate_limited","error":"synthetic rate limit"}]}`)
						return
					}
					io.WriteString(w, `{"data":[{"index":0,"embedding":[1,2]}]}`)
				}))
				defer es.Close()
				cfg.Embedder = config.EmbedderConfig{Enabled: true, Provider: tc.embedProvider, BaseURL: es.URL,
					ProductFURL: es.URL + "/unused", QueryFURL: es.URL, APIKey: "fixture-key"}
				opt.embedLedger, opt.embedCap, opt.embedPrice = filepath.Join(dir, "embeddings.jsonl"), "0.000003", "1"
				if tc.name != "missing" {
					data := tc.existing
					if data == "prior" {
						data = `{"ts":"2026-01-01T00:00:00Z","run_id":"prior-run","id":"prior-question","texts":1,"bytes":3,"estimated_usd":0.000003,"status":null}` + "\n"
					}
					if err := os.WriteFile(opt.embedLedger, []byte(data), 0600); err != nil {
						t.Fatal(err)
					}
				}
			}

			var stderr bytes.Buffer
			code := runEvalAgentWithGraph(t.Context(), opt, cfg, &stderr, evalSafetyNoGraph, agent.WithEvalStore(evalSafetyStore{}))
			if code != tc.wantCode || len(script.sent()) != tc.llm || int(embeds.Load()) != tc.embedCount {
				t.Fatalf("exit=%d llm=%d embeds=%d stderr=%s", code, len(script.sent()), embeds.Load(), &stderr)
			}
			if tc.name == "output-limit" && !strings.Contains(stderr.String(), "output_ceiling_tokens") {
				t.Fatalf("missing output ceiling diagnostic: %s", &stderr)
			}
			if tc.wantCode == 0 || tc.wantRows > 0 {
				rows := agentEvalRows(t, f, tc.wantRows)
				firstID := "one"
				if tc.route == "responses" && tc.wantRows == 1 {
					firstID = "chain#t1"
				}
				if rows[0]["id"] != firstID {
					t.Fatalf("completed row was lost: %v", rows[0])
				}
				if tc.name == "unflagged-429" {
					if rows[0]["embed_calls"] != nil || rows[0]["embed_errors"] != nil {
						t.Fatalf("changed unflagged row: %v", rows[0])
					}
				} else if rows[0]["embed_calls"] != float64(tc.embedCalls) || rows[0]["embed_errors"] != float64(tc.embedErrors) {
					t.Fatalf("unexpected embedding counts: %v", rows[0])
				}
			} else if raw, err := os.ReadFile(f.out); (err != nil && !os.IsNotExist(err)) || len(raw) != 0 {
				t.Fatalf("interrupted run wrote answers: %q, %v", raw, err)
			}

			if tc.embedCount > 0 {
				records := readJudgeEvalRows(t, opt.embedLedger)
				last := records[len(records)-1]
				if len(records) != 2 || records[0]["status"] != nil || last["status"] != float64(tc.embedStatus) ||
					last["bytes"] != float64(3) || last["texts"] != float64(1) || last["estimated_usd"] != .000003 ||
					last["run_id"] != f.runID || last["id"] != "one" {
					t.Fatalf("embedding records: %v", records)
				}
			}
			ledger := readJudgeEvalRows(t, f.ledger)
			lastKind := ledger[len(ledger)-1]["kind"]
			if (lastKind == "close") != (tc.wantCode == 0) || tc.wantCode == 5 && tc.source == "llm" && lastKind != "settle" {
				t.Fatalf("wrong final LLM ledger row: %v", ledger[len(ledger)-1])
			}
			if tc.source == "" {
				if opt.stopFile != "" {
					if _, err := os.Lstat(opt.stopFile); !os.IsNotExist(err) {
						t.Fatalf("unexpected stop file: %v", err)
					}
				}
				return
			}
			if tc.name == "marker-write-failure" {
				if !strings.Contains(stderr.String(), "write stop file") {
					t.Fatalf("missing write diagnostic: %s", &stderr)
				}
				return
			}
			data, err := os.ReadFile(opt.stopFile)
			if err != nil {
				t.Fatal(err)
			}
			var marker map[string]any
			if err := json.Unmarshal(data, &marker); err != nil {
				t.Fatal(err)
			}
			retry := ""
			if tc.source == "llm" {
				retry = "17"
			}
			status, fields := 429, 6
			switch tc.name {
			case "stream-body-limit":
				status, fields, retry = 200, 7, ""
				if marker["code"] != "429" {
					t.Fatalf("marker code: %v", marker)
				}
			case "json-body-limit":
				status, fields, retry = 200, 7, ""
				if marker["code"] != "rate_limit_exceeded" {
					t.Fatalf("marker code: %v", marker)
				}
			case "furls-body-limit":
				status, fields = 200, 7
				if marker["code"] != "RATE_LIMITED" {
					t.Fatalf("marker code: %v", marker)
				}
			}
			if len(marker) != fields || marker["at"] == nil || marker["run_id"] != f.runID || marker["id"] != tc.stopID ||
				marker["source"] != tc.source || marker["status"] != float64(status) || marker["retry_after"] != retry {
				t.Fatalf("incorrect marker: %v", marker)
			}
			if info, err := os.Stat(opt.stopFile); err != nil || info.Mode().Perm() != 0600 {
				t.Fatalf("stop-file mode: %v %v", info, err)
			}
			// Use a malformed marker and missing ledger to show the CLI stops
			// before configuration, ledger or any connection is needed.
			if err := os.WriteFile(opt.stopFile, []byte("unreadable as JSON"), 0600); err != nil {
				t.Fatal(err)
			}
			f.ledger += ".missing"
			if code := runEvalAgent(f.args("--stop-file", opt.stopFile)[1:], &stderr); code != 5 ||
				len(script.sent()) != tc.llm || int(embeds.Load()) != tc.embedCount {
				t.Fatalf("start with marker: code=%d stderr=%s", code, &stderr)
			}
		})
	}
}

func TestEvalAgentResumeAfterStop(t *testing.T) {
	run := func(dir, endpoint, embedEndpoint, genesis string) int {
		opt := evalAgentOptions{
			questions: filepath.Join(dir, "questions.jsonl"), out: filepath.Join(dir, "answers.jsonl"),
			ledger: filepath.Join(dir, "llm.jsonl"), genesis: genesis, runID: "resume-fixture", allotment: "10",
			arm: "DS", family: "A", manifest: strings.Repeat("a", 64),
			stopFile: filepath.Join(dir, "stop.json"), snapshotID: "synthetic",
			embedLedger: filepath.Join(dir, "embeddings.jsonl"), embedCap: "0.000014", embedPrice: "1",
		}
		cfg := config.Config{
			Agent: config.AgentConfig{
				Enabled: true, BaseURL: endpoint, Model: agentEvalTestModel, Auth: config.AuthStatic, MaxTokens: new(2048),
			},
			Embedder: config.EmbedderConfig{Enabled: true, Provider: "openai", BaseURL: embedEndpoint},
		}
		var stderr bytes.Buffer
		code := runEvalAgentWithGraph(t.Context(), opt, cfg, &stderr, evalSafetyNoGraph, agent.WithEvalStore(evalSafetyStore{}))
		t.Logf("exit=%d stderr=%s", code, &stderr)
		return code
	}
	if os.Getenv(evalSafetyChild) == "resume-fixture" {
		if code := run(os.Getenv("GKG_TEST_EVAL_DIR"), os.Getenv("GKG_TEST_EVAL_URL"),
			os.Getenv("GKG_TEST_EVAL_EMBED_URL"), os.Getenv("GKG_TEST_EVAL_GENESIS")); code != 5 {
			t.Fatalf("initial run exit=%d, want 5", code)
		}
		return
	}

	srv, script := startAgentEvalProvider(t, func(w http.ResponseWriter, n int, _ agentEvalWireRequest) {
		switch n {
		case 0, 3:
			agentEvalReply(w, "", agentEvalTool("t", "search", `{"query":"fixture","kind":"entity","limit":1}`))
		case 2:
			w.WriteHeader(http.StatusTooManyRequests)
		default:
			agentEvalReply(w, "Fixture reply.")
		}
	})
	es := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		io.WriteString(w, `{"data":[{"index":0,"embedding":[1,2]}]}`)
	}))
	defer es.Close()
	dir := t.TempDir()
	embeddings := filepath.Join(dir, "embeddings.jsonl")
	if err := os.WriteFile(embeddings, nil, 0600); err != nil {
		t.Fatal(err)
	}
	f := agentEvalFixture{questions: filepath.Join(dir, "questions.jsonl"), out: filepath.Join(dir, "answers.jsonl"),
		ledger: filepath.Join(dir, "llm.jsonl"), runID: "resume-fixture", allotment: "10"}
	f.setLedger(t, "DS", agentEvalTestModel)
	writeJudgeEvalInput(t, f.questions, paidEvalQuestion("one", false), paidEvalQuestion("two", false))

	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestEvalAgentResumeAfterStop$")
	cmd.Env = append(os.Environ(), evalSafetyChild+"=resume-fixture", "GKG_TEST_EVAL_DIR="+dir,
		"GKG_TEST_EVAL_URL="+srv.URL, "GKG_TEST_EVAL_EMBED_URL="+es.URL, "GKG_TEST_EVAL_GENESIS="+f.genesis)
	if raw, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("initial run: %v\n%s", err, raw)
	}
	before, err := os.ReadFile(f.out)
	if err != nil || len(before) == 0 || bytes.Count(before, []byte("\n")) != 1 || len(script.sent()) != 3 {
		t.Fatalf("stopped output=%q calls=%d err=%v", before, len(script.sent()), err)
	}
	if err := os.Remove(filepath.Join(dir, "stop.json")); err != nil {
		t.Fatal(err)
	}
	if code := run(dir, srv.URL, es.URL, f.genesis); code != 0 || len(script.sent()) != 5 {
		t.Fatalf("resume exit=%d calls=%d", code, len(script.sent()))
	}
	after, err := os.ReadFile(f.out)
	if err != nil || !bytes.HasPrefix(after, before) {
		t.Fatalf("resume changed the saved prefix: %q, err=%v", after, err)
	}
	rows := agentEvalRows(t, f, 2)
	if rows[0]["id"] != "one" || rows[1]["id"] != "two" {
		t.Fatalf("resume appended the wrong row: %v", rows)
	}
	records := readJudgeEvalRows(t, embeddings)
	if len(records) != 4 || records[0]["id"] != "one" || records[2]["id"] != "two" ||
		records[1]["reservation"] != float64(1) || records[3]["reservation"] != float64(3) {
		t.Fatalf("resume did not reuse the embedding ledger: %v", records)
	}
}

func TestEvalAgentSafetyFlags(t *testing.T) {
	var stderr bytes.Buffer
	if code := runEvalAgent([]string{"--help"}, &stderr); code != 0 {
		t.Fatalf("help: %d %s", code, &stderr)
	}
	for _, text := range []string{"-stop-file", "-embed-ledger", "-embed-cap", "-embed-price", "one token per byte"} {
		if !strings.Contains(stderr.String(), text) {
			t.Errorf("help is missing %q", text)
		}
	}
}

func TestEvalAgentExistingStopFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stop.json")
	if err := os.WriteFile(path, []byte("interrupted marker write"), 0600); err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	if code := runEvalAgent([]string{"--stop-file", path}, &stderr); code != 5 ||
		!strings.Contains(stderr.String(), "stop file already exists") {
		t.Fatalf("exit=%d stderr=%s", code, &stderr)
	}
}

func TestEvalAgentStopFolderMissing(t *testing.T) {
	path := filepath.Join(t.TempDir(), "missing", "stop.json")
	var stderr bytes.Buffer
	if code := runEvalAgent([]string{"--stop-file", path}, &stderr); code != 2 ||
		!strings.Contains(stderr.String(), "stop file folder") {
		t.Fatalf("exit=%d stderr=%s", code, &stderr)
	}
}

func TestEvalAgentRefusesEmptyStopFile(t *testing.T) {
	var stderr bytes.Buffer
	if code := runEvalAgent([]string{"--stop-file="}, &stderr); code != 2 || !strings.Contains(stderr.String(), "--stop-file requires a nonempty value") {
		t.Fatalf("exit=%d stderr=%s", code, &stderr)
	}
}

func TestEvalAgentRefusesStopFileAliases(t *testing.T) {
	for _, test := range []struct{ field, kind string }{
		{"--out", "direct"}, {"--out", "directory link"}, {"--out", "other case"},
		{"--ledger", "symbolic link"}, {"--embed-ledger", "hard link"},
	} {
		t.Run(test.field+"/"+test.kind, func(t *testing.T) {
			dir := t.TempDir()
			opt := evalAgentOptions{out: filepath.Join(dir, "answers"), ledger: filepath.Join(dir, "ledger"), embedLedger: filepath.Join(dir, "embeddings")}
			paths := map[string]string{"--out": opt.out, "--ledger": opt.ledger, "--embed-ledger": opt.embedLedger}
			path := paths[test.field]
			opt.stopFile = filepath.Join(dir, "stop")
			var err error
			switch test.kind {
			case "direct":
				opt.stopFile = path
			case "directory link":
				if err = os.Symlink(dir, opt.stopFile); err == nil {
					opt.stopFile = filepath.Join(opt.stopFile, filepath.Base(path))
				}
			case "other case":
				opt.stopFile = filepath.Join(dir, strings.ToUpper(filepath.Base(path)))
			default:
				if err := os.WriteFile(path, []byte("fixture ledger"), 0600); err != nil {
					t.Fatal(err)
				}
				if test.kind == "hard link" {
					err = os.Link(path, opt.stopFile)
				} else {
					err = os.Symlink(path, opt.stopFile)
				}
			}
			if err != nil {
				t.Fatal(err)
			}
			var stderr bytes.Buffer
			args := []string{"--out", opt.out, "--ledger", opt.ledger, "--embed-ledger", opt.embedLedger, "--stop-file", opt.stopFile}
			if code := runEvalAgent(args, &stderr); code != 2 || !strings.Contains(stderr.String(), "--stop-file must refer to a different file than "+test.field) {
				t.Fatalf("exit=%d stderr=%s", code, &stderr)
			}
			if _, err := os.Lstat(opt.out); !os.IsNotExist(err) {
				t.Fatalf("output was created: %v", err)
			}
		})
	}
}

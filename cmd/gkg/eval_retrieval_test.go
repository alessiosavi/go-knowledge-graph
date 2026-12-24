package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/alessiosavi/go-knowledge-graph/internal/chunkread"
	"github.com/alessiosavi/go-knowledge-graph/internal/graph"
	"github.com/alessiosavi/go-knowledge-graph/internal/graph/graphtest"
	"github.com/alessiosavi/go-knowledge-graph/internal/reteval"
)

func TestEvalRetrievalFlags(t *testing.T) {
	for _, args := range [][]string{{"eval-retrieval"}, {"eval-retrieval", "--k", "0"}, {"eval-retrieval", "--k", "bogus"}, {"eval-retrieval", "--bogus"}, {"eval-retrieval", "--questions", "missing.json", "--domain", "BAD"}} {
		var out, err bytes.Buffer
		if code := run(args, &out, &err); code != 2 {
			t.Errorf("%v exit=%d err=%s", args, code, err.String())
		}
	}
	var out, err bytes.Buffer
	if code := run([]string{"eval-retrieval", "--help"}, &out, &err); code != 0 {
		t.Fatalf("help exit=%d", code)
	}
	for _, flag := range []string{"-questions", "-agent", "-replay", "-k", "-out", "-domain"} {
		if !strings.Contains(err.String(), flag) {
			t.Errorf("help missing %s", flag)
		}
	}
	out.Reset()
	usage(&out)
	if !strings.Contains(out.String(), "eval-retrieval") {
		t.Fatal("usage missing eval-retrieval")
	}
}

func TestEvalRetrievalAgentWarning(t *testing.T) {
	dir := t.TempDir()
	configPath := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(configPath, []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GKG_CONFIG", configPath)
	t.Setenv("GKG_AGENT_ENABLED", "true")
	var out, stderr bytes.Buffer
	code := run([]string{"eval-retrieval", "--agent", "--questions", filepath.Join(t.TempDir(), "missing.json")}, &out, &stderr)
	if code != 2 || !strings.Contains(stderr.String(), "warning: --agent calls the configured agent provider and spends money") {
		t.Fatalf("exit=%d stderr=%s", code, stderr.String())
	}
}

func TestEvalRetrievalAgentDisabled(t *testing.T) {
	dir := t.TempDir()
	configPath := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(configPath, []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GKG_CONFIG", configPath)
	t.Setenv("GKG_AGENT_ENABLED", "false")
	t.Setenv("GKG_MEMGRAPH_URI", "bolt://127.0.0.1:1")
	questions := filepath.Join(dir, "questions.json")
	if err := os.WriteFile(questions, []byte(`{"schema":1,"questions":[{"id":"n","stratum":"null","question":"Where is Zorbo?","absent":["Zorbo"]}]}`), 0600); err != nil {
		t.Fatal(err)
	}
	var out, stderr bytes.Buffer
	code := run([]string{"eval-retrieval", "--agent", "--questions", questions}, &out, &stderr)
	if code != 2 || stderr.String() != "gkg eval-retrieval: agent is not enabled (agent.enabled=false)\n" || out.Len() != 0 {
		t.Fatalf("exit=%d stdout=%s stderr=%s", code, out.String(), stderr.String())
	}
}

func TestEvalRetrievalAgentReplayConflict(t *testing.T) {
	var out, stderr bytes.Buffer
	code := run([]string{"eval-retrieval", "--agent", "--replay", "stored.json", "--questions", "missing.json"}, &out, &stderr)
	if code != 2 || !strings.Contains(stderr.String(), "--agent and --replay") || strings.Contains(stderr.String(), "warning:") || out.Len() != 0 {
		t.Fatalf("exit=%d stdout=%s stderr=%s", code, out.String(), stderr.String())
	}
}

func TestEvalRetrievalCLI(t *testing.T) {
	st := graphtest.Store(t)
	ctx := context.Background()
	token := fmt.Sprintf("quillon%d", time.Now().UnixNano())
	doc, err := st.UpsertDocument(ctx, graph.DocumentInput{Kind: "text", Source: token + "/acme.txt", Hash: token})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := st.DeleteDocument(ctx, doc.ID); err != nil {
			t.Error(err)
		}
	})
	if err := st.PutChunks(ctx, doc.ID, []graph.Chunk{{Text: "Acme " + token + " owns Zorbo"}}); err != nil {
		t.Fatal(err)
	}
	if err := st.SetStatus(ctx, doc.ID, graph.StatusDone, ""); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	questions := filepath.Join(dir, "questions.json")
	set := reteval.QuestionSet{Schema: 1, Questions: []reteval.Question{{ID: "s", Stratum: "single", Question: token, Gold: []reteval.Anchor{{Source: "acme.txt", Quote: token + " owns"}}, Answer: []reteval.AnswerPart{{Names: []string{"Acme"}}}}}}
	b, err := json.Marshal(set)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(questions, b, 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GKG_MEMGRAPH_URI", os.Getenv(graphtest.URIEnv))
	t.Setenv("GKG_CONFIG", filepath.Join(dir, "config.yaml"))
	if err := os.WriteFile(filepath.Join(dir, "config.yaml"), []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GKG_EMBEDDER_ENABLED", "false")
	t.Setenv("GKG_AGENT_ENABLED", "false")
	// Like every other graph command, eval-retrieval bootstraps the store:
	// a graph without the text indexes must not fail the first question.
	migrationQuery(t, "DROP TEXT INDEX chunk_text_v2", nil)
	for _, row := range migrationQuery(t, "SHOW INDEX INFO", nil) {
		typ, _ := row.Get("index type")
		if strings.Contains(fmt.Sprint(typ), "name: chunk_text_v2)") {
			t.Fatal("chunk_text_v2 still exists: bootstrap recovery precondition not exercised")
		}
	}
	path := filepath.Join(dir, "report.json")
	var stdout, stderr bytes.Buffer
	if code := run([]string{"eval-retrieval", "--questions", questions, "--k", "1,5", "--out", path}, &stdout, &stderr); code != 0 {
		t.Fatalf("exit=%d stderr=%s", code, stderr.String())
	}
	b, err = os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var report reteval.Report
	if err := json.Unmarshal(b, &report); err != nil {
		t.Fatal(err)
	}
	if len(report.Questions) != 1 || report.Strata["single"]["chunk/question/recall@5"].Mean != 1 || !strings.Contains(stdout.String(), "95% CI") {
		t.Fatalf("report=%+v summary=%s", report, stdout.String())
	}
}

func TestEvalRetrievalAgentKeepsLinkedParentExact(t *testing.T) {
	f := graphtest.DomainScope(t)
	f.Link()
	parentChunk, childChunk := f.Documents[f.Parent]+"-c0", f.Documents[f.First]+"-c0"
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []struct{ Role string }
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		for _, msg := range req.Messages {
			if msg.Role == "tool" {
				fmt.Fprint(w, `{"choices":[{"message":{"content":"See the parent passage."}}]}`)
				return
			}
		}
		args := fmt.Sprintf(`{"ids":[%q,%q],"with_products":false}`, parentChunk, childChunk)
		fmt.Fprintf(w, `{"choices":[{"message":{"tool_calls":[{"id":"read","type":"function","function":{"name":"get_chunks","arguments":%q}}]}}]}`, args)
	}))
	t.Cleanup(provider.Close)

	dir := t.TempDir()
	configPath := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(configPath, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GKG_CONFIG", configPath)
	t.Setenv("GKG_MEMGRAPH_URI", os.Getenv(graphtest.URIEnv))
	t.Setenv("GKG_EMBEDDER_ENABLED", "false")
	t.Setenv("GKG_AGENT_ENABLED", "true")
	t.Setenv("GKG_AGENT_AUTH", "static")
	t.Setenv("GKG_AGENT_BASE_URL", provider.URL)
	t.Setenv("GKG_AGENT_API_KEY", "synthetic-test-key")
	questions := filepath.Join(dir, "questions.json")
	if err := os.WriteFile(questions, []byte(`{"schema":1,"questions":[{"id":"n","stratum":"null","question":"Read these passages?","absent":["alwaysabsentfixture"]}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "report.json")
	var stdout, stderr bytes.Buffer
	if code := run([]string{"eval-retrieval", "--agent", "--questions", questions, "--domain", f.Parent, "--exact-scope", "--out", path}, &stdout, &stderr); code != 0 {
		t.Fatalf("exit=%d stderr=%s", code, stderr.String())
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var report reteval.Report
	if err := json.Unmarshal(b, &report); err != nil {
		t.Fatal(err)
	}
	if len(report.Questions) != 1 || report.Questions[0].Agent == nil || len(report.Questions[0].Agent.Evidence) != 1 {
		t.Fatalf("want one agent tool result: %s", b)
	}
	var result chunkread.Result
	if err := json.Unmarshal(report.Questions[0].Agent.Evidence[0].Result, &result); err != nil {
		t.Fatal(err)
	}
	if len(result.Chunks) != 1 || result.Chunks[0].ID != parentChunk || len(result.Meta.Missing) != 1 || result.Meta.Missing[0] != childChunk {
		t.Fatalf("parent scope %s retrieved the wrong passages: %+v", f.Parent, result)
	}
}

func TestEvalRetrievalPartialAgentFailure(t *testing.T) {
	st := graphtest.Store(t)
	ctx := context.Background()
	token := fmt.Sprintf("quillon%d", time.Now().UnixNano())
	doc, err := st.UpsertDocument(ctx, graph.DocumentInput{Kind: "text", Source: token + "/acme.txt", Hash: token})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := st.DeleteDocument(ctx, doc.ID); err != nil {
			t.Error(err)
		}
	})
	if err := st.PutChunks(ctx, doc.ID, []graph.Chunk{{Text: "Acme " + token + " owns Zorbo"}}); err != nil {
		t.Fatal(err)
	}
	if err := st.SetStatus(ctx, doc.ID, graph.StatusDone, ""); err != nil {
		t.Fatal(err)
	}
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []struct{ Role, Content string } `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		for _, msg := range req.Messages {
			if msg.Role == "user" && strings.HasSuffix(msg.Content, " unavailable") {
				w.WriteHeader(http.StatusUnauthorized)
				fmt.Fprint(w, `{"error":{"message":"synthetic provider failure"}}`)
				return
			}
		}
		fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","content":"Acme"},"finish_reason":"stop"}]}`)
	}))
	defer provider.Close()
	dir := t.TempDir()
	configPath := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(configPath, []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GKG_CONFIG", configPath)
	t.Setenv("GKG_MEMGRAPH_URI", os.Getenv(graphtest.URIEnv))
	t.Setenv("GKG_EMBEDDER_ENABLED", "false")
	t.Setenv("GKG_AGENT_ENABLED", "true")
	t.Setenv("GKG_AGENT_BASE_URL", provider.URL)
	t.Setenv("GKG_AGENT_API_KEY", "synthetic-test-key")
	t.Setenv("GKG_AGENT_STREAM", "false")
	good := reteval.Question{ID: "scored", Stratum: "single", Question: token, Gold: []reteval.Anchor{{Quote: token + " owns"}}, Answer: []reteval.AnswerPart{{Names: []string{"Acme"}}}}
	bad := good
	bad.ID, bad.Question = "failed", token+" unavailable"
	for _, tc := range []struct {
		name string
		qs   []reteval.Question
		want int
	}{
		{"partial", []reteval.Question{bad, good}, 1},
		{"all-failed", []reteval.Question{bad}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			questions := filepath.Join(dir, tc.name+"-questions.json")
			b, err := json.Marshal(reteval.QuestionSet{Schema: 1, Questions: tc.qs})
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(questions, b, 0600); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(dir, tc.name+"-report.json")
			var stdout, stderr bytes.Buffer
			code := run([]string{"eval-retrieval", "--agent", "--questions", questions, "--out", path}, &stdout, &stderr)
			b, err = os.ReadFile(path)
			if err != nil {
				t.Fatalf("report not written: %v; exit=%d stderr=%s", err, code, stderr.String())
			}
			var report struct {
				Questions []reteval.QuestionResult     `json:"questions"`
				Failed    []struct{ ID, Error string } `json:"failed"`
			}
			if err := json.Unmarshal(b, &report); err != nil {
				t.Fatal(err)
			}
			if code != 1 || len(report.Questions) != tc.want || len(report.Failed) != 1 || report.Failed[0].ID != "failed" || report.Failed[0].Error == "" || !strings.Contains(stderr.String(), "1 failed question") || !strings.Contains(stdout.String(), "95% CI") {
				t.Fatalf("exit=%d report=%+v stdout=%s stderr=%s", code, report, stdout.String(), stderr.String())
			}
		})
	}
}

func TestEvalRetrievalNamesCLI(t *testing.T) {
	path := filepath.Join(t.TempDir(), "names.jsonl")
	for _, tc := range []struct {
		args   []string
		data   string
		code   int
		expect string
	}{
		{[]string{path}, `{"snapshot":"s","id":"a","kind":"entity","slice":"x","gold":["e"],"baseline":[],"candidate":["e"]}`, 0, ""},
		{[]string{path}, "{", 1, ""},
		{[]string{path + ".missing"}, "", 1, ""},
		{nil, "", 2, "usage"},
		{[]string{"--help"}, "", 0, "usage"},
	} {
		if err := os.WriteFile(path, []byte(tc.data), 0600); err != nil {
			t.Fatal(err)
		}
		var out, stderr bytes.Buffer
		code := runEvalRetrieval(append([]string{"names"}, tc.args...), &out, &stderr)
		if code != tc.code {
			t.Fatalf("exit %d want %d: %s", code, tc.code, stderr.String())
		}
		if tc.data != "" && tc.code == 0 {
			var report reteval.NameReport
			if err := json.Unmarshal(out.Bytes(), &report); err != nil || report.Schema != 1 || report.Groups["entity/x"] == nil || report.Groups["entity/x"].Candidate.Hit1 != 1 || stderr.Len() != 0 {
				t.Fatalf("report %s stderr %s err %v", out.String(), stderr.String(), err)
			}
		} else if out.Len() != 0 || stderr.Len() == 0 || !strings.Contains(stderr.String(), tc.expect) {
			t.Fatalf("code %d out %s err %s", code, out.String(), stderr.String())
		}
	}
}

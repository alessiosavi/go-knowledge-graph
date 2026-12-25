package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/alessiosavi/go-knowledge-graph/internal/agent"
	"github.com/alessiosavi/go-knowledge-graph/internal/obs"
)

func TestEvalAgentEngineCountsAndResume(t *testing.T) {
	srv, script := startAgentEvalProvider(t, func(w http.ResponseWriter, n int, _ agentEvalWireRequest) {
		if n%2 == 0 {
			fmt.Fprintf(w, `{"model":"fixture-revision","choices":[{"message":{"tool_calls":[%s]}}]}`,
				agentEvalTool("search", "search", `{"query":"fixture","kind":"entity"}`))
			return
		}
		io.WriteString(w, `{"model":"fixture-revision","choices":[{"message":{"content":"Fixture reply."}}]}`)
	})
	logs := new(bytes.Buffer)
	previous := slog.Default()
	slog.SetDefault(obs.LogTo(logs))
	t.Cleanup(func() { slog.SetDefault(previous) })
	for _, route := range []string{evalAskRoute, evalResponsesRoute} {
		t.Run(route, func(t *testing.T) {
			q := paidEvalQuestion("one", true)
			if route == evalResponsesRoute {
				q = structuredEvalQuestion("one")
				q["domain"] = evalAnswerTestDomain
			}
			f, opt, cfg := paidEvalFixture(t, srv.URL, false, "10", q)
			opt.route, opt.snapshotID = route, "fixture"
			cfg.Agent.APIKey = "fixture-secret-canary"
			run := func(want int) string {
				t.Helper()
				var stderr bytes.Buffer
				if code := runEvalAgentWithGraph(t.Context(), opt, cfg, &stderr, evalSafetyNoGraph, agent.WithEvalStore(evalSafetyStore{})); code != want {
					t.Fatalf("exit = %d, want %d, stderr = %s", code, want, &stderr)
				}
				return stderr.String()
			}
			logs.Reset()
			run(0)
			row := agentEvalRows(t, f, 1)[0]
			engine, engineOK := row["engine"].(map[string]any)
			counts, countsOK := row["counts"].(map[string]any)
			if !engineOK || len(engine) != 5 || engine["provider_model"] != "fixture-revision" ||
				!countsOK || counts["first_search"] != "entity" || counts["searches"] != float64(1) {
				t.Fatalf("missing engine or counts in eval row: %v, %v", engine, counts)
			}
			log := map[string]any(nil)
			for _, line := range bytes.Split(bytes.TrimSpace(logs.Bytes()), []byte("\n")) {
				var entry map[string]any
				if err := json.Unmarshal(line, &entry); err != nil {
					t.Fatal(err)
				}
				if entry["msg"] == "agent ask" {
					log = entry
				}
			}
			if !reflect.DeepEqual(log["counts"], counts) {
				t.Fatalf("log counts = %v, row counts = %v", log["counts"], counts)
			}
			for _, key := range []string{"digest", "build", "prompts_sha256", "tools_sha256", "provider_model"} {
				logKey := key
				if key == "digest" {
					logKey = "engine"
				}
				if engine[key] == nil || log[logKey] != engine[key] {
					t.Errorf("log %s = %v, row %s = %v", logKey, log[logKey], key, engine[key])
				}
			}
			raw, err := os.ReadFile(f.out)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(raw), cfg.Agent.APIKey) || strings.Contains(logs.String(), cfg.Agent.APIKey) {
				t.Fatal("configured credential leaked into telemetry")
			}

			before := len(script.sent())
			run(0)
			digest := engine["digest"]
			engine["digest"] = strings.Repeat("0", 64)
			writeJudgeEvalInput(t, f.out, row)
			if err := run(2); !strings.Contains(err, "answer engine digest mismatch") {
				t.Fatalf("mismatch message = %s", err)
			}
			engine["digest"] = digest
			delete(row, "engine")
			writeJudgeEvalInput(t, f.out, row)
			if err := run(2); !strings.Contains(err, "answer engine digest missing") {
				t.Fatalf("missing digest message = %s", err)
			}
			if len(script.sent()) != before {
				t.Fatal("resume of a complete or incompatible run sent a provider request")
			}
			if route == evalAskRoute {
				q2 := paidEvalQuestion("different", false)
				other, otherOpt, _ := paidEvalFixture(t, srv.URL, false, "10", q2)
				opt = otherOpt
				opt.snapshotID = "fixture"
				run(0)
				second := agentEvalRows(t, other, 1)[0]
				if !reflect.DeepEqual(second["engine"], engine) || second["settings_hash"] == row["settings_hash"] {
					t.Fatal("changing the question list must change the settings hash only")
				}
			}
		})
	}
}

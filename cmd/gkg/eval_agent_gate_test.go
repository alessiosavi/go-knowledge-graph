package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/alessiosavi/go-knowledge-graph/internal/config"
)

func TestEvalAgentFailedAnswerPersistsBeforeStop(t *testing.T) {
	for _, tc := range []struct {
		name, body, class string
		status            int
		wantStop          bool
	}{
		{"success", `{"contract":"gkg-answer/1"}`, "", 200, false},
		{"http", `{"error":"invalid_request"}`, "invalid_request", 400, false},
		{"timeout", `{"error":"timeout"}`, "timeout", 504, false},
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
			row, stop := evalAgentAnswerRow(t.Context(), h, q, evalAgentMetadata{ID: q.id})
			check := func() error { return errors.New("stop after started attempt") }
			if err := appendEvalAgentAttempt(f, json.NewEncoder(f), row, check); err == nil {
				t.Fatal("missing stop")
			}
			rows := readJudgeEvalRows(t, f.Name())
			if len(rows) != 1 || rows[0]["id"] != q.id || rows[0]["http_status"] != float64(tc.status) ||
				row.ErrorClass != tc.class || (stop != nil) != tc.wantStop {
				t.Fatalf("rows=%v stop=%v", rows, stop)
			}
		})
	}
}

func TestEvalAgentSettingsHashBindsAnswerInputs(t *testing.T) {
	cfg := config.Config{}
	opt := evalAgentOptions{route: evalAnswerRoute, providerArm: "DS", legs: map[string]bool{"chunk_dense": false}}
	questions := []evalAgentQuestion{{id: "row", answer: []byte(`{"question":"Where is it?"}`)}}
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
	check(cfg, opt, []evalAgentQuestion{{id: "row", answer: []byte(`{"question":"What changed?"}`)}})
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
		"route": "answer", "snapshot_id": "snap-a", "settings_hash": "hash-a",
	})
	opt := evalAgentOptions{out: path, arm: "baseline", manifest: "manifest", route: "answer", snapshotID: "snap-a", settingsHash: "hash-a"}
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
			if err != nil || !done["row"] {
				t.Fatalf("resume: %v, %v", done, err)
			}
			f.Close()
		} else if err == nil || !strings.Contains(err.Error(), field) {
			t.Fatalf("%s mismatch: %v", field, err)
		}
	}
}

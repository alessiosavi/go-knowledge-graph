package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const gateTestUsage = `{"input_tokens":2,"output_tokens":1,"total_tokens":3,"steps":1,"tool_calls":0,"estimated":false}`

type gateTestFiles struct {
	root, manifest, run, out string
}

func evalGateDigest(raw []byte) string { return fmt.Sprintf("%x", sha256.Sum256(raw)) }

func evalGateWrite(t *testing.T, path string, raw []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
}

func evalGateJSON(t *testing.T, value any) []byte {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func evalGateRead(t *testing.T, path string) []byte {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func evalGateObject(t *testing.T, raw []byte) map[string]any {
	t.Helper()
	var value map[string]any
	if err := json.Unmarshal(raw, &value); err != nil {
		t.Fatal(err)
	}
	return value
}

func newEvalGateFiles(t *testing.T) gateTestFiles {
	t.Helper()
	root := t.TempDir()
	f := gateTestFiles{root, filepath.Join(root, "manifest.json"), filepath.Join(root, "run"), filepath.Join(root, "report")}
	pins := map[string]string{}
	for path, content := range map[string]string{
		"normal.jsonl":  "{\"id\":\"n1\",\"input\":\"Synthetic input A\",\"domain\":\"fixture\",\"include\":[\"all\"]}\n{\"id\":\"n2\",\"input\":\"Synthetic input B\",\"domain\":\"fixture\",\"include\":[\"all\"]}\n",
		"other.jsonl":   "{\"id\":\"o1\",\"input\":\"Synthetic input C\",\"domain\":\"fixture\",\"include\":[\"all\"]}\n",
		"gold.jsonl":    "",
		"rubrics.jsonl": "{\"set\":\"normal\",\"row_id\":\"n1\",\"rubric_id\":\"r1\",\"text\":\"Synthetic rubric\",\"absolute\":false}\n",
	} {
		raw := []byte(content)
		evalGateWrite(t, filepath.Join(root, path), raw)
		pins[path] = evalGateDigest(raw)
	}
	manifest := map[string]any{
		"version": 1, "domain": "fixture", "kind": "regression", "labels": "labels.jsonl",
		"gold": "gold.jsonl", "rubrics": "rubrics.jsonl", "files": pins,
		"thresholds": map[string]any{"t1": 1, "t2": 0.25, "floor": 1},
		"sets": []map[string]any{
			{"name": "normal", "file": "normal.jsonl", "kind": "fixed"},
			{"name": "other", "file": "other.jsonl", "kind": "fixed", "repeats": 2},
		},
	}
	evalGateWrite(t, f.manifest, evalGateJSON(t, manifest))
	watermarks := map[string]any{
		"domain": "fixture", "active_release_id": nil, "done_documents": 3,
		"stores": map[string]any{"fixture": map[string]any{
			"seen_seq": 0, "snapshot_seq": 0, "product_count": 1, "variant_count": 0, "edge_count": 0,
			"pushed_at": nil, "release_id": nil, "materialized_activation_seq": nil,
		}},
	}
	var phases []map[string]any
	for _, phase := range []string{"start", "resume", "end"} {
		at := "2026-01-01T00:00:00Z"
		if phase == "end" {
			at = "2026-01-01T00:00:01Z"
		}
		phases = append(phases, map[string]any{"phase": phase, "at": at,
			"idle": map[string]int{"in_flight_documents": 0}, "watermarks": watermarks})
	}
	baseSHA, candidateSHA, vocabulary := strings.Repeat("a", 40), strings.Repeat("b", 40), strings.Repeat("d", 64)
	evalGateWrite(t, filepath.Join(f.run, "run.json"), evalGateJSON(t, map[string]any{
		"version": 1, "run_id": "fixture-run", "base_sha": baseSHA, "candidate_sha": candidateSHA, "cap_usd": 4,
		"finalized": true, "terminal_failure": nil, "phases": phases, "vocabulary": map[string]string{"fixture": vocabulary},
	}))
	for _, arm := range []string{"base", "candidate"} {
		sha, vocab := baseSHA, ""
		if arm == "candidate" {
			sha, vocab = candidateSHA, vocabulary
		}
		for _, set := range []string{"normal", "other"} {
			ids, repeats := []string{"n1", "n2"}, 3
			if set == "other" {
				ids, repeats = []string{"o1"}, 2
			}
			for repeat := 1; repeat <= repeats; repeat++ {
				inv := fmt.Sprintf("fixture-run-%s-%s-%d-1", arm, set, repeat)
				var rows []byte
				for _, id := range ids {
					answer := fmt.Sprintf(`{"contract":"gkg-answer/2","id":"fixture-result","status":"completed","domain":"fixture","output_text":"Sample.","products":[{"product_id":"p1","title":"Part A"}],"alternatives":[{"product_id":"p2","title":"Part B"}],"passages":[],"usage":%s}`, gateTestUsage)
					row := map[string]any{
						"id": id, "arm": arm, "route": "responses", "http_status": 200, "response": json.RawMessage(answer),
						"pre_cleaning_reply": "Sample.", "settings_hash": evalGateDigest([]byte(arm + set)),
						"snapshot_id": "fixture-run", "manifest": pins[set+".jsonl"], "ms": 10,
					}
					rows = append(append(rows, evalGateJSON(t, row)...), '\n')
				}
				evalGateWrite(t, filepath.Join(f.run, "outputs", inv+".jsonl"), rows)
				evalGateWrite(t, filepath.Join(f.run, "receipts", inv+".json"), evalGateJSON(t, map[string]any{
					"version": 1, "run_id": "fixture-run", "arm": arm, "set": set, "repeat": repeat, "attempt": 1,
					"image_id": "image-" + arm, "git_sha": sha, "env_sha256": evalGateDigest([]byte(arm)),
					"questions_sha256": pins[set+".jsonl"], "output_sha256": evalGateDigest(rows), "exit_status": 0,
					"rows_written": len(ids), "truncated_bytes": 0, "settled_usd": 0.01, "ledger": arm + ".jsonl",
					"invocation_id": inv, "started_at": "2026-01-01T00:00:00Z", "ended_at": "2026-01-01T00:00:01Z",
					"vocabulary_sha256": vocab,
				}))
			}
		}
	}
	return f
}

func (f gateTestFiles) invoke(t *testing.T, args ...string) (int, string, string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	code := run(append([]string{"eval-gate"}, args...), &stdout, &stderr)
	return code, stdout.String(), stderr.String()
}

func (f gateTestFiles) score(t *testing.T, status string) map[string]any {
	t.Helper()
	code, stdout, stderr := f.invoke(t, "score", "--manifest", f.manifest, "--run", f.run, "--out", f.out)
	if code != 0 || strings.TrimSpace(stdout) != status {
		t.Fatalf("score = (%d, %q, %q), want %s", code, stdout, stderr, status)
	}
	report := evalGateObject(t, evalGateRead(t, filepath.Join(f.out, "report.json")))
	if report["status"] != status || !bytes.Contains(evalGateRead(t, filepath.Join(f.out, "report.md")), []byte(status)) {
		t.Fatalf("reports do not agree on %s", status)
	}
	return report
}

func TestEvalGateScoreBlindLabelsAndRescore(t *testing.T) {
	f := newEvalGateFiles(t)
	first := f.score(t, "NEEDS-LABELS")["meta"].(map[string]any)
	code, blind, stderr := f.invoke(t, "labels", "export", "--manifest", f.manifest, "--run", f.run)
	if code != 0 || strings.Contains(blind, "base") || strings.Contains(blind, "candidate") || !strings.Contains(blind, "Synthetic rubric") ||
		!strings.Contains(blind, "Part A") || !strings.Contains(blind, "Part B") || !strings.Contains(blind, "Synthetic input A") {
		t.Fatalf("blind export = (%d, %q, %q)", code, blind, stderr)
	}
	importEvalGateVotes(t, f, blind)
	f.out = filepath.Join(f.root, "rescore")
	last := f.score(t, "PASS")["meta"].(map[string]any)
	if first["manifest_digest"] != last["manifest_digest"] || first["receipt_set_digest"] != last["receipt_set_digest"] || first["label_revision_digest"] == last["label_revision_digest"] {
		t.Fatal("rescore must change only the label revision binding")
	}
	cand := last["candidate"].(map[string]any)
	settings := cand["settings_hashes"].(map[string]any)
	if cand["vocabulary_sha256"] != strings.Repeat("d", 64) || len(settings) != 2 || settings["normal"] == settings["other"] ||
		cand["settings_hash"] != evalGateDigest(evalGateJSON(t, settings)) {
		t.Fatalf("unexpected candidate bindings: %v", cand)
	}
	if code, got, err := f.invoke(t, "labels", "export", "--manifest", f.manifest, "--run", f.run); code != 0 || got != "" {
		t.Fatalf("labeled export = (%d, %q, %q)", code, got, err)
	}
}

func importEvalGateVotes(t *testing.T, f gateTestFiles, blind string) {
	t.Helper()
	var votes bytes.Buffer
	enc := json.NewEncoder(&votes)
	for _, raw := range strings.Split(strings.TrimSpace(blind), "\n") {
		item := evalGateObject(t, []byte(raw))
		verdict := "right"
		if item["kind"] == "rubric" {
			verdict = "pass"
		}
		if err := enc.Encode(map[string]any{"id": item["id"], "verdict": verdict, "by": "fixture-judge", "at": "2026-01-01T00:00:00Z"}); err != nil {
			t.Fatal(err)
		}
	}
	path := filepath.Join(f.root, "votes.jsonl")
	evalGateWrite(t, path, votes.Bytes())
	code, _, stderr := f.invoke(t, "labels", "import", "--manifest", f.manifest, "--run", f.run, path)
	if code != 0 {
		t.Fatalf("import = (%d, %q)", code, stderr)
	}
}

func (f gateTestFiles) edit(t *testing.T, path string, mutate func(map[string]any)) {
	t.Helper()
	obj := evalGateObject(t, evalGateRead(t, path))
	mutate(obj)
	evalGateWrite(t, path, evalGateJSON(t, obj))
}

func TestEvalGateIncompleteEvidence(t *testing.T) {
	const inv = "fixture-run-candidate-normal-2-1"
	for _, tc := range []struct {
		name, finding string
		mutate        func(*testing.T, gateTestFiles)
	}{
		{"missing receipt", "missing successful receipt", func(t *testing.T, f gateTestFiles) {
			if err := os.Remove(filepath.Join(f.run, "receipts", inv+".json")); err != nil {
				t.Fatal(err)
			}
		}},
		{"bad output hash", "output hash", func(t *testing.T, f gateTestFiles) {
			evalGateWrite(t, filepath.Join(f.run, "outputs", inv+".jsonl"), []byte("{}\n"))
		}},
		{"missing row", "missing output row", func(t *testing.T, f gateTestFiles) {
			path := filepath.Join(f.run, "outputs", inv+".jsonl")
			row, _, _ := bytes.Cut(evalGateRead(t, path), []byte("\n"))
			evalGateWrite(t, path, row)
			f.edit(t, filepath.Join(f.run, "receipts", inv+".json"), func(r map[string]any) { r["output_sha256"], r["rows_written"] = evalGateDigest(row), 1 })
		}},
		{"manifest hash", "manifest file hash", func(t *testing.T, f gateTestFiles) {
			evalGateWrite(t, filepath.Join(f.root, "gold.jsonl"), []byte("\n"))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newEvalGateFiles(t)
			tc.mutate(t, f)
			report := f.score(t, "INCOMPLETE")
			if !strings.Contains(string(evalGateJSON(t, report["reasons"])), tc.finding) {
				t.Fatalf("findings = %v", report["reasons"])
			}
		})
	}
	for _, tc := range []struct {
		field string
		value any
	}{
		{"git_sha", strings.Repeat("c", 40)}, {"image_id", "other-image"}, {"env_sha256", strings.Repeat("c", 64)},
		{"questions_sha256", strings.Repeat("c", 64)}, {"run_id", "other-run"}, {"exit_status", 4},
		{"vocabulary_sha256", strings.Repeat("c", 64)},
	} {
		t.Run(tc.field, func(t *testing.T) {
			f := newEvalGateFiles(t)
			f.edit(t, filepath.Join(f.run, "receipts", inv+".json"), func(r map[string]any) { r[tc.field] = tc.value })
			f.score(t, "INCOMPLETE")
		})
	}
	for _, tc := range []struct {
		name   string
		change func(map[string]any)
	}{
		{"unfinalized", func(r map[string]any) { r["finalized"] = false }},
		{"terminal_failure", func(r map[string]any) { r["terminal_failure"] = "ledger stopped" }},
		{"missing_end", func(r map[string]any) { r["phases"] = r["phases"].([]any)[:2] }},
		{"missing_idle", func(r map[string]any) { delete(r["phases"].([]any)[1].(map[string]any), "idle") }},
		{"busy", func(r map[string]any) {
			r["phases"].([]any)[1].(map[string]any)["idle"] = map[string]int{"in_flight_documents": 1}
		}},
		{"missing_watermarks", func(r map[string]any) { delete(r["phases"].([]any)[1].(map[string]any), "watermarks") }},
		{"watermark_changed", func(r map[string]any) {
			r["phases"].([]any)[1].(map[string]any)["watermarks"].(map[string]any)["active_release_id"] = "changed"
		}},
		{"missing_activation", func(r map[string]any) {
			delete(r["phases"].([]any)[1].(map[string]any)["watermarks"].(map[string]any)["stores"].(map[string]any)["fixture"].(map[string]any), "materialized_activation_seq")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newEvalGateFiles(t)
			f.edit(t, filepath.Join(f.run, "run.json"), tc.change)
			f.score(t, "INCOMPLETE")
		})
	}
	for _, field := range []string{"settings_hash", "id"} {
		t.Run("bad row "+field, func(t *testing.T) {
			f := newEvalGateFiles(t)
			path := filepath.Join(f.run, "outputs", inv+".jsonl")
			rows := evalGateRead(t, path)
			old, next := evalGateDigest([]byte("candidatenormal")), strings.Repeat("c", 64)
			if field == "id" {
				old, next = "\"n2\"", "\"n1\""
			}
			rows = bytes.ReplaceAll(rows, []byte(old), []byte(next))
			evalGateWrite(t, path, rows)
			f.edit(t, filepath.Join(f.run, "receipts", inv+".json"), func(r map[string]any) { r["output_sha256"] = evalGateDigest(rows) })
			f.score(t, "INCOMPLETE")
		})
	}
}

func TestEvalGateAttempts(t *testing.T) {
	const inv = "fixture-run-candidate-normal-2-1"
	const retry = "fixture-run-candidate-normal-2-2"
	for _, success := range []bool{false, true} {
		t.Run(fmt.Sprint(success), func(t *testing.T) {
			f := newEvalGateFiles(t)
			path := filepath.Join(f.run, "receipts", inv+".json")
			r := evalGateObject(t, evalGateRead(t, path))
			if !success {
				r["exit_status"] = 2
				evalGateWrite(t, path, evalGateJSON(t, r))
			}
			r["invocation_id"], r["attempt"], r["exit_status"] = retry, 2, 0
			evalGateWrite(t, filepath.Join(f.run, "receipts", retry+".json"), evalGateJSON(t, r))
			evalGateWrite(t, filepath.Join(f.run, "outputs", retry+".jsonl"), evalGateRead(t, filepath.Join(f.run, "outputs", inv+".jsonl")))
			if success {
				f.score(t, "INCOMPLETE")
				return
			}
			report := f.score(t, "NEEDS-LABELS")
			meta := report["meta"].(map[string]any)
			attempts := meta["failed_attempts"].([]any)
			if len(attempts) != 1 || attempts[0].(map[string]any)["invocation_id"] != inv {
				t.Fatalf("failed attempts = %v", attempts)
			}
			for _, metric := range report["candidate_metrics"].([]any) {
				if metric.(map[string]any)["settled_usd"] != 0.01 {
					t.Fatalf("failure was scored: %v", metric)
				}
			}
		})
	}
}

func TestEvalGateCalibration(t *testing.T) {
	f := newEvalGateFiles(t)
	var panel = `{
	  "version":1,"provenance":{"source":"synthetic archived panel","base_sha":"first","candidate_sha":"second"},
	  "thresholds":{"t1":0,"t2":0,"floor":1},
	  "base":[{"set":"normal","repeat":1,"rows":[{"id":"q1","arm":"base","error":false,"response":{"output_text":"Sample.","products":[{"product_id":"p1","title":"Sample"}]}}]}],
	  "candidate":[{"set":"normal","repeat":1,"rows":[{"id":"q1","arm":"candidate","error":false,"response":{"output_text":"Sample.","products":[]}}]}],
	  "labels":[{"set":"normal","row_id":"q1","product_id":"p1","verdict":"right","by":"tester","at":"2026-01-01"}]
	}`
	path := filepath.Join(f.root, "panel.json")
	evalGateWrite(t, path, []byte(panel))
	code, stdout, stderr := f.invoke(t, "import", "--panel", path, "--out", f.out)
	if code != 0 || strings.TrimSpace(stdout) != "CALIBRATION" {
		t.Fatalf("calibration = (%d, %q, %q)", code, stdout, stderr)
	}
	report := evalGateObject(t, evalGateRead(t, filepath.Join(f.out, "report.json")))
	provenance := report["meta"].(map[string]any)["calibration"].(map[string]any)
	if report["status"] != "CALIBRATION" || !strings.Contains(string(evalGateJSON(t, report["reasons"])), "\"rule\":\"f\"") ||
		len(report["rule_outcomes"].([]any)) != 7 || provenance["panel_sha256"] != evalGateDigest([]byte(panel)) {
		t.Fatalf("calibration report = %v", report)
	}
}

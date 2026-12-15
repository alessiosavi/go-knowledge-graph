package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const reviewInvocation = "fixture-run-candidate-normal-1-1"

func reviewFinalizedRun(t *testing.T) gateTestFiles {
	t.Helper()
	f := newEvalGateFiles(t)
	code, blind, stderr := f.invoke(t, "labels", "export", "--manifest", f.manifest, "--run", f.run)
	if code != 0 {
		t.Fatalf("blind export = %d (%s)", code, stderr)
	}
	importEvalGateVotes(t, f, blind)
	return f
}

func reviewReceipts(t *testing.T, f gateTestFiles, arm, set string) []string {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join(f.run, "receipts", "fixture-run-"+arm+"-"+set+"-*.json"))
	if err != nil || len(paths) == 0 {
		t.Fatalf("receipt fixtures: %v, %v", paths, err)
	}
	return paths
}

func reviewPinFile(t *testing.T, f gateTestFiles, name string, raw []byte) string {
	t.Helper()
	evalGateWrite(t, filepath.Join(f.root, name), raw)
	digest := evalGateDigest(raw)
	f.edit(t, f.manifest, func(m map[string]any) { m["files"].(map[string]any)[name] = digest })
	return digest
}

func reviewReplaceOutput(t *testing.T, f gateTestFiles, r map[string]any, old, updated string) {
	t.Helper()
	output := filepath.Join(f.run, "outputs", r["invocation_id"].(string)+".jsonl")
	raw := evalGateRead(t, output)
	if !bytes.Contains(raw, []byte(old)) {
		t.Fatalf("fixture output does not contain %q", old)
	}
	changed := bytes.ReplaceAll(raw, []byte(old), []byte(updated))
	evalGateWrite(t, output, changed)
	r["output_sha256"] = evalGateDigest(changed)
}

func reviewRetry(t *testing.T, f gateTestFiles, exit int, spend float64) {
	t.Helper()
	path := filepath.Join(f.run, "receipts", reviewInvocation+".json")
	r := evalGateObject(t, evalGateRead(t, path))
	successSpend := r["settled_usd"]
	r["exit_status"], r["settled_usd"] = exit, spend
	evalGateWrite(t, path, evalGateJSON(t, r))
	retry := strings.TrimSuffix(reviewInvocation, "-1") + "-2"
	r["invocation_id"], r["attempt"], r["exit_status"], r["settled_usd"] = retry, 2, 0, successSpend
	evalGateWrite(t, filepath.Join(f.run, "receipts", retry+".json"), evalGateJSON(t, r))
	evalGateWrite(t, filepath.Join(f.run, "outputs", retry+".jsonl"),
		evalGateRead(t, filepath.Join(f.run, "outputs", reviewInvocation+".jsonl")))
}

func TestReviewRejectInvalidGateEvidence(t *testing.T) {
	for _, tc := range []struct {
		name, finding string
		mutate        func(*testing.T, gateTestFiles)
	}{
		{"receipt_outside_probe_window", "outside the probe window", func(t *testing.T, f gateTestFiles) {
			f.edit(t, filepath.Join(f.run, "receipts", reviewInvocation+".json"), func(r map[string]any) {
				r["started_at"], r["ended_at"] = "2025-01-01T00:00:00Z", "2025-01-01T00:00:01Z"
			})
		}},
		{"receipt_ends_after_end_probe", "outside the probe window", func(t *testing.T, f gateTestFiles) {
			f.edit(t, filepath.Join(f.run, "receipts", reviewInvocation+".json"), func(r map[string]any) {
				r["ended_at"] = "2026-01-01T00:00:01.001Z"
			})
		}},
		{"questions_for_different_domain", "question domain differs", func(t *testing.T, f gateTestFiles) {
			path := filepath.Join(f.root, "normal.jsonl")
			original := evalGateRead(t, path)
			oldDigest := evalGateDigest(original)
			newDigest := reviewPinFile(t, f, "normal.jsonl", bytes.ReplaceAll(original, []byte(`"domain":"fixture"`), []byte(`"domain":"other-domain"`)))
			for _, path := range reviewReceipts(t, f, "*", "normal") {
				f.edit(t, path, func(r map[string]any) {
					reviewReplaceOutput(t, f, r, oldDigest, newDigest)
					reviewReplaceOutput(t, f, r, `"domain":"fixture"`, `"domain":"other-domain"`)
					r["questions_sha256"] = newDigest
				})
			}
		}},
		{"response_for_different_domain", "response domain differs", func(t *testing.T, f gateTestFiles) {
			f.edit(t, filepath.Join(f.run, "receipts", reviewInvocation+".json"), func(r map[string]any) {
				reviewReplaceOutput(t, f, r, `"domain":"fixture"`, `"domain":"other-domain"`)
			})
		}},
		{"response_missing_domain", "response domain differs", func(t *testing.T, f gateTestFiles) {
			f.edit(t, filepath.Join(f.run, "receipts", reviewInvocation+".json"), func(r map[string]any) {
				reviewReplaceOutput(t, f, r, `"domain":"fixture",`, "")
			})
		}},
		{"failed_attempt_completed_response_for_different_domain", "response domain differs", func(t *testing.T, f gateTestFiles) {
			reviewRetry(t, f, 2, 0.01)
			f.edit(t, filepath.Join(f.run, "receipts", reviewInvocation+".json"), func(r map[string]any) {
				reviewReplaceOutput(t, f, r, `"domain":"fixture"`, `"domain":"other-domain"`)
			})
		}},
		{"probes_for_different_domain", "watermark domain differs", func(t *testing.T, f gateTestFiles) {
			f.edit(t, filepath.Join(f.run, "run.json"), func(r map[string]any) {
				for _, phase := range r["phases"].([]any) {
					phase.(map[string]any)["watermarks"].(map[string]any)["domain"] = "other-domain"
				}
			})
		}},
		{"probes_missing_domain", "watermark domain differs", func(t *testing.T, f gateTestFiles) {
			f.edit(t, filepath.Join(f.run, "run.json"), func(r map[string]any) {
				for _, phase := range r["phases"].([]any) {
					delete(phase.(map[string]any)["watermarks"].(map[string]any), "domain")
				}
			})
		}},
		{"promotion_without_absolute_checks", "absolute gold row or rubric in the frozen matrix", func(t *testing.T, f gateTestFiles) {
			f.edit(t, f.manifest, func(m map[string]any) { m["kind"] = "promotion" })
		}},
		{"promotion_with_unbound_absolute_checks", "absolute gold row or rubric in the frozen matrix", func(t *testing.T, f gateTestFiles) {
			f.edit(t, f.manifest, func(m map[string]any) { m["kind"] = "promotion" })
			reviewPinFile(t, f, "gold.jsonl", []byte(`{"row_id":"unbound","absolute":true,"expect":"cards","alternatives":"any"}`))
			reviewPinFile(t, f, "rubrics.jsonl", []byte(`{"set":"other","row_id":"n1","rubric_id":"r2","text":"Synthetic rubric","absolute":true}`))
		}},
		{"ledger_stop_then_success", "ledger stop", func(t *testing.T, f gateTestFiles) {
			reviewRetry(t, f, 4, 0.01)
		}},
		{"settled_spend_above_run_cap", "settled spend exceeds run cap", func(t *testing.T, f gateTestFiles) {
			f.edit(t, filepath.Join(f.run, "receipts", reviewInvocation+".json"), func(r map[string]any) { r["settled_usd"] = 5 })
		}},
		{"failed_attempt_pushes_total_over_cap", "settled spend exceeds run cap", func(t *testing.T, f gateTestFiles) {
			f.edit(t, filepath.Join(f.run, "run.json"), func(r map[string]any) { r["cap_usd"] = 0.1 })
			reviewRetry(t, f, 2, 0.01)
		}},
		{"settled_spend_just_over_cap", "settled spend exceeds run cap", func(t *testing.T, f gateTestFiles) {
			f.edit(t, filepath.Join(f.run, "run.json"), func(r map[string]any) { r["cap_usd"] = 0.1 })
			f.edit(t, filepath.Join(f.run, "receipts", reviewInvocation+".json"), func(r map[string]any) {
				r["settled_usd"] = json.Number("0.0100000000000000001")
			})
		}},
		{"vocabulary_missing_on_candidate", "candidate receipt vocabulary digest differs", func(t *testing.T, f gateTestFiles) {
			for _, p := range reviewReceipts(t, f, "candidate", "*") {
				f.edit(t, p, func(r map[string]any) { delete(r, "vocabulary_sha256") })
			}
		}},
		{"output_symlink_outside_run", "cannot read invocation output", func(t *testing.T, f gateTestFiles) {
			output := filepath.Join(f.run, "outputs", reviewInvocation+".jsonl")
			external := filepath.Join(f.root, "external.jsonl")
			evalGateWrite(t, external, evalGateRead(t, output))
			if err := os.Remove(output); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(external, output); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := reviewFinalizedRun(t)
			tc.mutate(t, f)
			report := f.score(t, "INCOMPLETE")
			if !strings.Contains(string(evalGateJSON(t, report["reasons"])), tc.finding) {
				t.Fatalf("reasons = %v, want %q", report["reasons"], tc.finding)
			}
		})
	}
}

func TestReviewSpendAtCap(t *testing.T) {
	f := reviewFinalizedRun(t)
	f.edit(t, filepath.Join(f.run, "run.json"), func(r map[string]any) { r["cap_usd"] = 0.1 })
	f.score(t, "PASS")
}

func TestReviewSpendWithoutPerArmCap(t *testing.T) {
	f := reviewFinalizedRun(t)
	f.edit(t, filepath.Join(f.run, "receipts", reviewInvocation+".json"), func(r map[string]any) { r["settled_usd"] = 2.5 })
	f.score(t, "PASS")
}

func TestReviewPromotionWithAbsoluteCheck(t *testing.T) {
	for _, tc := range []struct {
		name, file, row string
	}{
		{"gold", "gold.jsonl", `{"row_id":"n1","absolute":true,"expect":"cards","alternatives":"any"}`},
		{"rubric", "rubrics.jsonl", `{"set":"normal","row_id":"n1","rubric_id":"r1","text":"Synthetic rubric","absolute":true}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := reviewFinalizedRun(t)
			f.edit(t, f.manifest, func(m map[string]any) { m["kind"] = "promotion" })
			reviewPinFile(t, f, tc.file, []byte(tc.row))
			f.score(t, "PASS")
		})
	}
}

func TestReviewBaseVocabularyIndependent(t *testing.T) {
	f := reviewFinalizedRun(t)
	for _, p := range reviewReceipts(t, f, "base", "*") {
		f.edit(t, p, func(r map[string]any) { r["vocabulary_sha256"] = strings.Repeat("e", 64) })
	}
	f.score(t, "PASS")
}

func TestReviewBlindExportDistinctRubrics(t *testing.T) {
	f := newEvalGateFiles(t)
	for _, path := range reviewReceipts(t, f, "candidate", "normal") {
		f.edit(t, path, func(r map[string]any) {
			reviewReplaceOutput(t, f, r, "Sample.", "Distinct sample.")
		})
	}
	code, stdout, stderr := f.invoke(t, "labels", "export", "--manifest", f.manifest, "--run", f.run)
	if code != 0 {
		t.Fatalf("blind export = %d (%s)", code, stderr)
	}
	answers := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(stdout), "\n") {
		item := evalGateObject(t, []byte(line))
		for _, key := range []string{"arm", "repeat", "settings_hash", "output_sha256", "snapshot_id"} {
			if _, present := item[key]; present {
				t.Fatalf("exported provenance field %s", key)
			}
		}
		if answer, ok := item["answer"].(string); ok {
			answers[answer] = item["id"].(string)
		}
	}
	if len(answers) != 2 || answers["Sample."] == "" || answers["Distinct sample."] == "" || answers["Sample."] == answers["Distinct sample."] {
		t.Fatalf("blind rubric answers = %v", answers)
	}
}

func TestReviewPassingPanelStaysCalibration(t *testing.T) {
	f := newEvalGateFiles(t)
	const panel = `{
		"version":1,"provenance":{"source":"synthetic archive","base_sha":"first","candidate_sha":"second"},
		"thresholds":{"t1":0,"t2":0,"floor":1},
		"base":[{"set":"normal","repeat":1,"rows":[{"id":"q1","arm":"base","error":false,"response":{"output_text":"Sample.","products":[{"product_id":"p1","title":"Part A"}]}}]}],
		"candidate":[{"set":"normal","repeat":1,"rows":[{"id":"q1","arm":"candidate","error":false,"response":{"output_text":"Sample.","products":[{"product_id":"p1","title":"Part A"}]}}]}],
		"labels":[{"set":"normal","row_id":"q1","product_id":"p1","verdict":"right","by":"review-judge","at":"2026-01-01"}]
	}`
	path := filepath.Join(f.root, "passing-panel.json")
	evalGateWrite(t, path, []byte(panel))
	code, stdout, stderr := f.invoke(t, "import", "--panel", path, "--out", f.out)
	if code != 0 || strings.TrimSpace(stdout) != "CALIBRATION" {
		t.Fatalf("calibration = (%d, %q, %q)", code, stdout, stderr)
	}
	report := evalGateObject(t, evalGateRead(t, filepath.Join(f.out, "report.json")))
	if report["status"] != "CALIBRATION" {
		t.Fatalf("published status = %v", report["status"])
	}
	rules := report["rule_outcomes"].([]any)
	if len(rules) != 7 {
		t.Fatalf("rules = %v", rules)
	}
	for _, rule := range rules {
		if rule.(map[string]any)["status"] != "pass" {
			t.Fatalf("outcome = %v, want pass", rule)
		}
	}
}

func TestReviewFailedRescoreInvalidatesStalePass(t *testing.T) {
	f := reviewFinalizedRun(t)
	f.score(t, "PASS")
	f.edit(t, filepath.Join(f.run, "run.json"), func(r map[string]any) { r["finalized"] = false })
	path := filepath.Join(f.out, "report.md")
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	code, stdout, stderr := f.invoke(t, "score", "--manifest", f.manifest, "--run", f.run, "--out", f.out)
	if code != 2 || stdout != "" {
		t.Fatalf("publication = (%d, %q, %q), want exit 2 without a verdict", code, stdout, stderr)
	}
	if _, err := os.Stat(filepath.Join(f.out, "report.json")); !os.IsNotExist(err) {
		t.Fatalf("failed rescore left report.json present or inaccessible: %v", err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	f.score(t, "INCOMPLETE")
}

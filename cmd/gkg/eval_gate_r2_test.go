package main

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func requireR2Incomplete(t *testing.T, f gateTestFiles, finding string) {
	t.Helper()
	report := f.score(t, "INCOMPLETE")
	if !strings.Contains(string(evalGateJSON(t, report["reasons"])), finding) {
		t.Fatalf("reasons = %v, want %q", report["reasons"], finding)
	}
}

func TestR2UnhashedFailedResponse(t *testing.T) {
	for _, tc := range []struct {
		name         string
		rowsWritten  int
		removeOutput bool
	}{
		{"written rows and cross-domain output", 2, false},
		{"written rows alone", 2, true},
		{"output artifact alone", 0, false},
		{"no output evidence", 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := reviewFinalizedRun(t)
			reviewRetry(t, f, 2, 0.01)
			f.edit(t, filepath.Join(f.run, "receipts", reviewInvocation+".json"), func(r map[string]any) {
				if tc.removeOutput {
					if err := os.Remove(filepath.Join(f.run, "outputs", reviewInvocation+".jsonl")); err != nil {
						t.Fatal(err)
					}
				} else {
					reviewReplaceOutput(t, f, r, `"domain":"fixture"`, `"domain":"other-domain"`)
				}
				r["rows_written"] = tc.rowsWritten
				delete(r, "output_sha256")
			})
			if tc.rowsWritten == 0 && tc.removeOutput {
				f.score(t, "PASS")
				return
			}
			requireR2Incomplete(t, f, "failed attempt output requires output_sha256")
		})
	}
}

func TestR2HashedFailedResponse(t *testing.T) {
	for _, tc := range []struct {
		name, lastLine, finding string
		rehash                  bool
	}{
		{"hash mismatch", `{"response":null}`, "output hash differs from receipt", false},
		{"later completed response in another domain", `{"id":null,"response":{"status":"completed","domain":"other-domain"}}`, "response domain differs", true},
		{"incomplete final line", `{"response":`, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := reviewFinalizedRun(t)
			reviewRetry(t, f, 2, 0.01)
			path := filepath.Join(f.run, "outputs", reviewInvocation+".jsonl")
			raw := append(evalGateRead(t, path), tc.lastLine...)
			evalGateWrite(t, path, raw)
			if tc.rehash {
				f.edit(t, filepath.Join(f.run, "receipts", reviewInvocation+".json"), func(r map[string]any) {
					r["output_sha256"] = evalGateDigest(raw)
				})
			}
			if tc.finding == "" {
				f.score(t, "PASS")
				return
			}
			requireR2Incomplete(t, f, tc.finding)
		})
	}
}

func TestR2MissingFailedReceipt(t *testing.T) {
	f := reviewFinalizedRun(t)
	reviewRetry(t, f, 4, 0.01)
	requireR2Incomplete(t, f, "ledger stop")
	if err := os.Remove(filepath.Join(f.run, "receipts", reviewInvocation+".json")); err != nil {
		t.Fatal(err)
	}
	f.out = filepath.Join(f.root, "missing-attempt-report")
	requireR2Incomplete(t, f, "missing attempt evidence")
}

func TestR2PerArmBudget(t *testing.T) {
	for _, arm := range []string{"base", "candidate"} {
		t.Run(arm, func(t *testing.T) {
			f := reviewFinalizedRun(t)
			invocation := strings.Replace(reviewInvocation, "candidate", arm, 1)
			f.edit(t, filepath.Join(f.run, "receipts", invocation+".json"), func(r map[string]any) {
				r["settled_usd"] = 2.5
			})
			requireR2Incomplete(t, f, "settled spend exceeds "+arm+" arm cap")
		})
	}
	t.Run("failed attempt counts", func(t *testing.T) {
		f := reviewFinalizedRun(t)
		reviewRetry(t, f, 2, 2)
		requireR2Incomplete(t, f, "settled spend exceeds candidate arm cap")
	})
}

func TestR2ExactReceiptDigest(t *testing.T) {
	f := reviewFinalizedRun(t)
	f.edit(t, filepath.Join(f.run, "run.json"), func(r map[string]any) { r["cap_usd"] = 0.1 })
	before := f.score(t, "PASS")["meta"].(map[string]any)["receipt_set_digest"]
	for _, tc := range []struct {
		spend, status string
	}{
		{"0.0100000000000000001", "INCOMPLETE"},
		{"1e-2", "PASS"},
	} {
		t.Run(tc.spend, func(t *testing.T) {
			f.edit(t, filepath.Join(f.run, "receipts", reviewInvocation+".json"), func(r map[string]any) {
				r["settled_usd"] = json.Number(tc.spend)
			})
			f.out = filepath.Join(f.root, "report-"+tc.spend)
			after := f.score(t, tc.status)["meta"].(map[string]any)["receipt_set_digest"]
			if before == after {
				t.Fatalf("changing recorded settled_usd to %s left the receipt-set digest at %s", tc.spend, before)
			}
		})
	}
}

type r2Writer func([]byte) (int, error)

func (w r2Writer) Write(p []byte) (int, error) { return w(p) }

func TestR2RescoreReportIdentity(t *testing.T) {
	f := reviewFinalizedRun(t)
	runRecord := filepath.Join(f.run, "run.json")
	f.edit(t, runRecord, func(r map[string]any) { r["finalized"] = false })
	printed := make(chan string, 1)
	release := make(chan struct{})
	defer close(release)
	code := make(chan int, 1)
	go func() {
		code <- runEvalGate([]string{"score", "--manifest", f.manifest, "--run", f.run, "--out", f.out}, r2Writer(func(p []byte) (int, error) {
			printed <- strings.TrimSpace(string(p))
			<-release
			return len(p), nil
		}), io.Discard)
	}()
	select {
	case status := <-printed:
		if status != "INCOMPLETE" {
			t.Fatalf("first score printed %q", status)
		}
	case firstExit := <-code:
		t.Fatalf("first score exited %d before publishing", firstExit)
	case <-time.After(5 * time.Second):
		t.Fatal("first score did not reach stdout")
	}
	firstOut := f.out
	firstJSON := filepath.Join(firstOut, "report.json")
	firstMD := filepath.Join(firstOut, "report.md")
	beforeJSON, beforeMD := evalGateRead(t, firstJSON), evalGateRead(t, firstMD)
	f.edit(t, runRecord, func(r map[string]any) { r["finalized"] = true })
	secondExit, stdout, stderr := f.invoke(t, "score", "--manifest", f.manifest, "--run", f.run, "--out", firstOut)
	if secondExit != 2 || stdout != "" || !strings.Contains(stderr, "new or empty directory") {
		t.Errorf("second score = (%d, %q, %q), want exit 2 and a directory diagnostic", secondExit, stdout, stderr)
	}
	release <- struct{}{}
	if firstExit := <-code; firstExit != 0 {
		t.Fatalf("first score exit = %d", firstExit)
	}
	if !bytes.Equal(evalGateRead(t, firstJSON), beforeJSON) || !bytes.Equal(evalGateRead(t, firstMD), beforeMD) {
		t.Error("the second score changed the first score's reports")
	}
	f.out = filepath.Join(f.root, "fresh-report")
	if err := os.Mkdir(f.out, 0700); err != nil {
		t.Fatal(err)
	}
	f.score(t, "PASS")
}

func TestR2ScoreRefusesUnrelatedOutputFiles(t *testing.T) {
	f := reviewFinalizedRun(t)
	evalGateWrite(t, filepath.Join(f.out, ".keep"), nil)
	code, stdout, stderr := f.invoke(t, "score", "--manifest", f.manifest, "--run", f.run, "--out", f.out)
	if code != 2 || stdout != "" || !strings.Contains(stderr, "new or empty directory") {
		t.Fatalf("score = (%d, %q, %q), want exit 2 and a directory diagnostic", code, stdout, stderr)
	}
	if entries, err := os.ReadDir(f.out); err != nil || len(entries) != 1 || entries[0].Name() != ".keep" {
		t.Fatalf("output directory after refusal: %v, %v", entries, err)
	}
}

package deploy_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"github.com/alessiosavi/go-knowledge-graph/internal/evalgate"
)

const gateFixtureSecret = "synthetic-secret-never-in-argv"
const gateRunnerIOFailure = "gkg-gate: runner I/O or command failure at line "

func TestMain(m *testing.M) {
	if child, ok := os.LookupEnv("GKG_GATE_TEST_CHILD"); ok {
		args := os.Args[1:]
		if child != "score" || len(args) != 8 || args[0] != "eval-gate" || args[1] != "score" ||
			args[2] != "--manifest" || args[4] != "--run" || args[6] != "--out" {
			os.Exit(2)
		}
		status, err := evalgate.PublishReport(args[7], true, func() (evalgate.Verdict, evalgate.Meta) {
			return evalgate.ScoreRun(args[3], args[5])
		})
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		fmt.Println(status)
		os.Exit(0)
	}
	os.Exit(m.Run())
}

type gateRunnerFixture struct {
	root, gate, manifest, budget, vocab, candidateEnv, bin string
}

func newGateRunnerFixture(t *testing.T, chained bool) gateRunnerFixture {
	t.Helper()
	root := t.TempDir()
	f := gateRunnerFixture{
		root: root, gate: filepath.Join(root, "gate"), bin: filepath.Join(root, "bin"),
		manifest: filepath.Join(root, "gate", "fixture", "manifest.json"),
		budget:   filepath.Join(root, "budget.json"), vocab: filepath.Join(root, "vocabulary.json"),
		candidateEnv: writeFixture(t, "GKG_API_KEY="+gateFixtureSecret),
	}
	pins := map[string]string{}
	files := map[string]string{"normal.jsonl": `{"id":"q","input":"First","domain":"fixture","include":["all"]}` + "\n", "gold.jsonl": "", "rubrics.jsonl": ""}
	set := map[string]any{"name": "normal", "file": "normal.jsonl", "kind": "fixed", "repeats": 2}
	if chained {
		files["normal.jsonl"] = `{"id":"q","turns":["First","Second"],"domain":"fixture","include":["all"]}` + "\n"
		set["history_profile"] = "webui"
	}
	for name, content := range files {
		gateFixtureWrite(t, filepath.Join(filepath.Dir(f.manifest), name), content, 0600)
		pins[name] = fmt.Sprintf("%x", sha256.Sum256([]byte(content)))
	}
	raw, err := json.Marshal(map[string]any{
		"version": 1, "domain": "fixture", "kind": "regression", "sets": []any{set}, "files": pins,
		"gold": "gold.jsonl", "rubrics": "rubrics.jsonl", "labels": "labels.jsonl",
		"thresholds": map[string]int{"t1": 1, "t2": 1, "floor": 1},
	})
	if err != nil {
		t.Fatal(err)
	}
	gateFixtureWrite(t, f.manifest, string(raw), 0600)
	budget := `{"model":"fixture","price_in_per_mtok":1,"price_out_per_mtok":2,"max_prompt_tokens":10000,"output_ceiling_tokens":5000,"ceiling_source":"fixture","embedding_usd":0.01}`
	gateFixtureWrite(t, f.budget, `{"base":`+budget+`,"candidate":`+budget+`}`, 0600)
	gateFixtureWrite(t, f.vocab, "{}\n", 0600)
	gateFixtureWrite(t, filepath.Join(root, ".deployed-sha"), strings.Repeat("a", 40)+"\n", 0600)
	for _, name := range []string{"labels", "deploy/box-data"} {
		gateFixtureWrite(t, filepath.Join(root, name, "fixture"), "", 0600)
	}
	for name, script := range map[string]string{
		"docker": gateDockerStub, "curl": gateCurlStub, "mv": gateMoveStub,
		"gkg":   "GKG_GATE_TEST_CHILD=score exec \"$GATE_TEST_BINARY\" \"$@\"\n",
		"git":   "test \"$3\" = archive && tar -cf - -C \"$GKG_ROOT\" deploy labels\n",
		"flock": "test \"$1\" = -n && test \"$2\" = 9\n",
	} {
		gateFixtureWrite(t, filepath.Join(f.bin, name), "#!/usr/bin/env bash\nset -euo pipefail\n"+script, 0700)
	}
	return f
}

func gateFixtureWrite(t *testing.T, path, value string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(value), mode); err != nil {
		t.Fatal(err)
	}
}

func gateFixtureRead(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func (f gateRunnerFixture) invoke(t *testing.T, mode, cap string, extra ...string) (string, error) {
	t.Helper()
	script := filepath.Join(repoRoot(t), "deploy/aws/box/gate-run.sh")
	args := []string{script, "--candidate", strings.Repeat("b", 40), "--candidate-env", f.candidateEnv,
		"--manifest", f.manifest, "--budget", f.budget, "--cap", cap, "--scorer", filepath.Join(f.bin, "gkg")}
	cmd := exec.Command("bash", append(args, extra...)...)
	cmd.Env = f.env(t, mode)
	out, err := cmd.CombinedOutput()
	if strings.Contains(string(out), gateFixtureSecret) {
		t.Fatal("runner leaked environment value")
	}
	return string(out), err
}

func (f gateRunnerFixture) env(t *testing.T, mode string) []string {
	t.Helper()
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return append(minimalEnv(), "PATH="+f.bin+":"+os.Getenv("PATH"), "GKG_ROOT="+f.root,
		"GKG_GATE_ROOT="+f.gate, "GKG_GATE_TEST_MODE="+mode, "FIXTURE_SECRET="+gateFixtureSecret,
		"GATE_TEST_BINARY="+binary, "LOGGING_MODE_FILE="+filepath.Join(f.root, "logging.mode"))
}

func (f gateRunnerFixture) resolveLabels(t *testing.T) {
	t.Helper()
	gateFixtureWrite(t, filepath.Join(filepath.Dir(f.manifest), "labels.jsonl"),
		`{"set":"normal","row_id":"q","product_id":"p1","verdict":"right","by":"fixture","at":"2026-12-15T20:00:00Z"}`+"\n", 0600)
}

func (f gateRunnerFixture) runDir(t *testing.T) string {
	t.Helper()
	dirs, err := filepath.Glob(filepath.Join(f.gate, "runs", "*", "run.json"))
	if err != nil || len(dirs) != 1 {
		t.Fatalf("run records = %v, %v", dirs, err)
	}
	return filepath.Dir(dirs[0])
}

func (f gateRunnerFixture) launches(t *testing.T) []string {
	t.Helper()
	path := filepath.Join(f.root, "launches")
	if _, err := os.Stat(path); os.IsNotExist(err) {
		return nil
	}
	return strings.Fields(gateFixtureRead(t, path))
}

func (f gateRunnerFixture) report(t *testing.T, want string) {
	t.Helper()
	run := f.runDir(t)
	dir := filepath.Join(f.gate, "reports", filepath.Base(run))
	var report struct{ Status string }
	raw := gateFixtureRead(t, filepath.Join(dir, "report.json"))
	if err := json.Unmarshal([]byte(raw), &report); err != nil || report.Status != want {
		t.Fatalf("published report = %s, want status %s (%v)", raw, want, err)
	}
	if got := gateFixtureRead(t, filepath.Join(dir, "report.md")); !strings.Contains(got, want) {
		t.Fatalf("published report.md = %q, want %s", got, want)
	}
	verdict, _ := evalgate.ScoreRun(f.manifest, run)
	if string(verdict.Status) != want {
		t.Fatalf("real scorer = %s, want %s (%+v)", verdict.Status, want, verdict.Reasons)
	}
}

func TestGateRunRefusesNonIdleAndOverCap(t *testing.T) {
	for _, tc := range []struct{ name, mode, cap, message string }{
		{"non-idle", "non-idle", "4", "non-idle"},
		{"cap-without-override", "", "4.01", "override"},
		{"cap-decimal-boundary", "", "4.00000000000000000001", "override"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newGateRunnerFixture(t, false)
			out, err := f.invoke(t, tc.mode, tc.cap)
			if err == nil || !strings.Contains(out, tc.message) || strings.Contains(out, gateRunnerIOFailure) ||
				len(f.launches(t)) != 0 {
				t.Fatalf("runner = %q, %v, launches = %v", out, err, f.launches(t))
			}
		})
	}
}

func TestGateRunAcceptsNamedCapOverride(t *testing.T) {
	f := newGateRunnerFixture(t, false)
	gateFixtureWrite(t, filepath.Join(f.gate, "overrides", "cap-owner-approved.txt"), "fixture authorization\n", 0600)
	if out, err := f.invoke(t, "", "4.01", "--run-id", "owner-approved"); err != nil {
		t.Fatalf("runner = %q, %v", out, err)
	}
	if run := filepath.Base(f.runDir(t)); run != "owner-approved" {
		t.Fatalf("used run id %s", run)
	}
	f.report(t, "NEEDS-LABELS")
}

func TestGateRunInterleavesAndPublishes(t *testing.T) {
	for _, chained := range []bool{false, true} {
		t.Run(fmt.Sprint("chained=", chained), func(t *testing.T) {
			f := newGateRunnerFixture(t, chained)
			if out, err := f.invoke(t, "", "4", "--vocabulary", f.vocab); err != nil {
				t.Fatalf("runner = %q, %v", out, err)
			}
			run := f.runDir(t)
			var want []string
			for repeat := 1; repeat <= 2; repeat++ {
				for _, arm := range []string{"base", "candidate"} {
					id := fmt.Sprintf("%s-%s-normal-%d-1", filepath.Base(run), arm, repeat)
					want = append(want, id)
					raw := gateFixtureRead(t, filepath.Join(run, "receipts", id+".json"))
					profile := "commerce"
					if chained {
						profile = "webui"
					}
					var receipt evalgate.Receipt
					vocab := ""
					if arm == "candidate" {
						vocab = fmt.Sprintf("%x", sha256.Sum256([]byte("{}\n")))
					}
					if err := json.Unmarshal([]byte(raw), &receipt); err != nil || receipt.HistoryProfile != profile ||
						receipt.VocabularySHA256 != vocab {
						t.Fatalf("incorrect receipt provenance: %s (%v)", raw, err)
					}
				}
			}
			if got := f.launches(t); !reflect.DeepEqual(got, want) {
				t.Fatalf("launches = %v, want %v", got, want)
			}
			f.report(t, "NEEDS-LABELS")
		})
	}
}

func TestGateRunResumesSameInvocationAndTruncatesTail(t *testing.T) {
	f := newGateRunnerFixture(t, true)
	if out, err := f.invoke(t, "closed-crash", "4"); err == nil {
		t.Fatalf("expected interruption, got %q", out)
	}
	run := f.runDir(t)
	id := filepath.Base(run) + "-base-normal-1-1"
	if out, err := f.invoke(t, "", "4", "--resume", filepath.Base(run)); err != nil {
		t.Fatalf("resume = %q, %v", out, err)
	}
	if got := f.launches(t); len(got) != 5 || got[0] != id || got[1] != id {
		t.Fatalf("did not relaunch the same invocation: %v", got)
	}
	raw := gateFixtureRead(t, filepath.Join(run, "receipts", id+".json"))
	var receipt evalgate.Receipt
	if err := json.Unmarshal([]byte(raw), &receipt); err != nil || receipt.TruncatedBytes != 5 || receipt.RowsWritten != 2 {
		t.Fatalf("incorrect recovered receipt: %s (%v)", raw, err)
	}
	if !strings.Contains(gateFixtureRead(t, filepath.Join(run, "run.json")), `"relaunch"`) {
		t.Fatal("missing relaunch provenance")
	}
	f.report(t, "NEEDS-LABELS")
}

func TestGateRunTerminalFailure(t *testing.T) {
	for _, tc := range []struct{ mode, failure string }{
		{"ledger-stop", "ledger_stop"},
		{"unclosed-crash", "ambiguous_interruption"},
		{"unclosed-failure", "budget_exhausted_by_failed_attempt"},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			f := newGateRunnerFixture(t, false)
			out, err := f.invoke(t, tc.mode, "4")
			run := f.runDir(t)
			if tc.mode == "unclosed-crash" {
				if err == nil {
					t.Fatal("expected interruption")
				}
				out, err = f.invoke(t, "", "4", "--resume", filepath.Base(run))
			}
			f.stopped(t, out, err, tc.failure, 1)
			if out, err := f.invoke(t, "", "4", "--resume", filepath.Base(run)); err == nil ||
				strings.Contains(out, gateRunnerIOFailure) {
				t.Fatalf("resumed terminal run: %s", out)
			}
		})
	}
}

func TestGateRunReportsUnguardedFunctionFailure(t *testing.T) {
	f := newGateRunnerFixture(t, false)
	out, err := f.invoke(t, "fail-run-record", "4", "--run-id", "fixture")
	status, ok := err.(*exec.ExitError)
	diagnostic := regexp.MustCompile("(?m)^" + regexp.QuoteMeta(gateRunnerIOFailure) + "[0-9]+$")
	if !ok || status.ExitCode() != 1 || len(diagnostic.FindAllString(out, -1)) != 1 {
		t.Fatalf("runner = %q, %v, want exit 1 and one I/O diagnostic", out, err)
	}
}

func TestGateRunRetriesKnownFailureWithNewInvocation(t *testing.T) {
	f := newGateRunnerFixture(t, false)
	if out, err := f.invoke(t, "closed-failure", "4"); err != nil {
		t.Fatalf("runner = %q, %v", out, err)
	}
	got := f.launches(t)
	if len(got) != 5 || got[1] != strings.TrimSuffix(got[0], "-1")+"-2" {
		t.Fatalf("retry launches = %v", got)
	}
	f.report(t, "NEEDS-LABELS")
}

func TestGateRunStopsWhenAttemptAllotmentMissing(t *testing.T) {
	for _, mode := range []string{"truncate-attempt-ledger", "pre-open-failure", "crash-after-missing-attempt-exit"} {
		t.Run(mode, func(t *testing.T) {
			f := newGateRunnerFixture(t, false)
			out, err := f.invoke(t, mode, "4", "--run-id", "fixture")
			run := f.runDir(t)
			attempt := "fixture-base-normal-1-1"
			receipt := filepath.Join(run, "receipts", attempt+".json")
			if mode == "crash-after-missing-attempt-exit" {
				if err == nil || len(f.launches(t)) != 1 {
					t.Fatalf("expected interruption after first exit checkpoint, got %q, %v, launches = %v", out, err, f.launches(t))
				}
				pin := exec.Command("jq", "-e", `.terminal_failure == null and (.finalized|not) and
					(.attempts | length == 1 and .[0].invocation_id == "fixture-base-normal-1-1" and .[0].exit_status == 2 and
					 .[0].ledger_prefix_bytes > 0 and (.[0].ledger_prefix_sha256 | length == 64))`, filepath.Join(run, "run.json"))
				if raw, err := pin.CombinedOutput(); err != nil {
					t.Fatalf("expected saved exit checkpoint before stop, got %s (%v)", raw, err)
				}
				if _, err := os.Stat(receipt); !os.IsNotExist(err) {
					t.Fatalf("expected interruption before receipt, got %v", err)
				}
				out, err = f.invoke(t, "", "4", "--resume", "fixture")
			}
			f.stopped(t, out, err, "attempt_ledger_missing", 1)
			if _, err := os.Stat(receipt); !os.IsNotExist(err) {
				t.Fatalf("unexpected receipt for missing allotment: %v", err)
			}
		})
	}

	t.Run("legacy-receipt", func(t *testing.T) {
		f := newGateRunnerFixture(t, false)
		if out, err := f.invoke(t, "crash-after-receipt", "4", "--run-id", "fixture"); err == nil {
			t.Fatalf("expected interruption, got %q", out)
		}
		run := f.runDir(t)
		ledger := gateFixtureRead(t, filepath.Join(run, "ledgers", "base.jsonl"))
		genesis := strings.SplitAfterN(ledger, "\n", 2)[0]
		// The receipt pins the genesis only. The live tail still contains the allotment.
		receipt := filepath.Join(run, "receipts", "fixture-base-normal-1-1.json")
		legacy := exec.Command("jq", "--argjson", "bytes", fmt.Sprint(len(genesis)), "--arg", "hash",
			fmt.Sprintf("%x", sha256.Sum256([]byte(genesis))),
			".exit_status=2 | .ledger_prefix_bytes=$bytes | .ledger_prefix_sha256=$hash", receipt)
		raw, err := legacy.Output()
		if err != nil {
			t.Fatal(err)
		}
		gateFixtureWrite(t, receipt, string(raw), 0600)
		record := filepath.Join(run, "run.json")
		raw, err = exec.Command("jq",
			".attempts[0].exit_status=2 | del(.attempts[0].ledger_prefix_bytes,.attempts[0].ledger_prefix_sha256)", record).Output()
		if err != nil {
			t.Fatal(err)
		}
		gateFixtureWrite(t, record, string(raw), 0600)
		out, err := f.invoke(t, "", "4", "--resume", "fixture")
		f.stopped(t, out, err, "attempt_ledger_missing", 1)
	})
}

func TestGateRunRefusesChangedDigest(t *testing.T) {
	for _, mode := range []string{"launch-vocabulary", "resume-vocabulary", "resume-budget"} {
		t.Run(mode, func(t *testing.T) {
			f := newGateRunnerFixture(t, false)
			stubMode := "closed-crash"
			if mode == "launch-vocabulary" {
				stubMode = "change-vocabulary"
			}
			out, err := f.invoke(t, stubMode, "4", "--vocabulary", f.vocab)
			if err == nil || len(f.launches(t)) != 1 {
				t.Fatalf("initial run = %q, %v", out, err)
			}
			if mode != "launch-vocabulary" {
				pattern := filepath.Join(f.gate, "vocabulary", "*", "fixture.json")
				paths, globErr := filepath.Glob(pattern)
				if globErr != nil || len(paths) != 1 {
					t.Fatalf("staged vocabulary = %v, %v", paths, globErr)
				}
				if mode == "resume-vocabulary" {
					gateFixtureWrite(t, paths[0], "tampered", 0600)
				} else {
					gateFixtureWrite(t, f.budget, gateFixtureRead(t, f.budget)+"\n", 0600)
				}
				out, err = f.invoke(t, "", "4", "--resume", filepath.Base(f.runDir(t)))
			}
			if err == nil || !strings.Contains(out, "digest") || strings.Contains(out, gateRunnerIOFailure) ||
				len(f.launches(t)) != 1 {
				t.Fatalf("digest refusal = %q, %v, launches = %v", out, err, f.launches(t))
			}
		})
	}
}

func (f gateRunnerFixture) stopped(t *testing.T, out string, err error, reason string, launches int) {
	t.Helper()
	if err == nil || !strings.Contains(out, "gkg-gate: "+reason+"\n") || strings.Contains(out, gateRunnerIOFailure) {
		t.Fatalf("runner = %q, %v, launches = %v, want named stop %s", out, err, f.launches(t), reason)
	}
	raw := gateFixtureRead(t, filepath.Join(f.runDir(t), "run.json"))
	var record evalgate.RunRecord
	if err := json.Unmarshal([]byte(raw), &record); err != nil || !record.Finalized ||
		record.TerminalFailure == nil || *record.TerminalFailure != reason {
		t.Fatalf("want finalized %s, got %s (%v)", reason, raw, err)
	}
	if got := f.launches(t); len(got) != launches {
		t.Fatalf("launches = %v, want %d", got, launches)
	}
	f.report(t, "INCOMPLETE")
}

func TestGateRunRejectsLedgerRollbackBeforeAdmission(t *testing.T) {
	f := newGateRunnerFixture(t, false)
	if out, err := f.invoke(t, "crash-after-receipt", "4", "--run-id", "fixture"); err == nil {
		t.Fatalf("expected interruption, got %q", out)
	}
	run := f.runDir(t)
	ledger := filepath.Join(run, "ledgers", "base.jsonl")
	saved := gateFixtureRead(t, ledger)
	receipt := gateFixtureRead(t, filepath.Join(run, "receipts", "fixture-base-normal-1-1.json"))
	gateFixtureWrite(t, ledger, strings.SplitAfterN(saved, "\n", 2)[0], 0600)
	out, err := f.invoke(t, "", "4", "--resume", "fixture")
	f.stopped(t, out, err, "ledger_rollback", 1)
	var pin struct {
		Bytes int    `json:"ledger_prefix_bytes"`
		Hash  string `json:"ledger_prefix_sha256"`
	}
	if err := json.Unmarshal([]byte(receipt), &pin); err != nil ||
		pin.Bytes != len(saved) || pin.Hash != fmt.Sprintf("%x", sha256.Sum256([]byte(saved))) {
		t.Fatalf("incorrect ledger prefix in receipt: %s (%v)", receipt, err)
	}
}

func TestGateRunRejectsLedgerRollbackBeforeReceipt(t *testing.T) {
	f := newGateRunnerFixture(t, false)
	f.resolveLabels(t)
	if out, err := f.invoke(t, "crash-after-attempt-exit", "4", "--run-id", "fixture"); err == nil {
		t.Fatalf("expected interruption, got %q", out)
	}
	run := f.runDir(t)
	receipt := filepath.Join(run, "receipts", "fixture-base-normal-2-1.json")
	if _, err := os.Stat(receipt); !os.IsNotExist(err) {
		t.Fatalf("expected interruption before receipt, got %v", err)
	}
	ledger := filepath.Join(run, "ledgers", "base.jsonl")
	saved := gateFixtureRead(t, ledger)
	previous := gateFixtureRead(t, filepath.Join(run, "receipts", "fixture-base-normal-1-1.json"))
	var pin struct {
		Bytes int    `json:"ledger_prefix_bytes"`
		Hash  string `json:"ledger_prefix_sha256"`
	}
	if err := json.Unmarshal([]byte(previous), &pin); err != nil || pin.Bytes <= 0 || pin.Bytes >= len(saved) ||
		pin.Hash != fmt.Sprintf("%x", sha256.Sum256([]byte(saved[:pin.Bytes]))) {
		t.Fatalf("invalid earlier ledger prefix: %s (%v)", previous, err)
	}
	if !strings.Contains(saved[pin.Bytes:], `"settled_usd":1.5`) {
		t.Fatalf("missing settled spend in failed attempt: %s", saved[pin.Bytes:])
	}
	raw := gateFixtureRead(t, filepath.Join(run, "run.json"))
	var record struct {
		Attempts []struct {
			Invocation string  `json:"invocation_id"`
			ExitStatus *int    `json:"exit_status"`
			Allotment  float64 `json:"allotment_usd"`
			Bytes      int     `json:"ledger_prefix_bytes"`
			Hash       string  `json:"ledger_prefix_sha256"`
		}
	}
	if err := json.Unmarshal([]byte(raw), &record); err != nil || len(record.Attempts) != 3 {
		t.Fatalf("unexpected attempts: %s (%v)", raw, err)
	}
	last := record.Attempts[2]
	if last.Invocation != "fixture-base-normal-2-1" || last.ExitStatus == nil || *last.ExitStatus != 2 || last.Allotment < 1.5 {
		t.Fatalf("failed attempt status or allotment missing: %+v", last)
	}
	gateFixtureWrite(t, ledger, saved[:pin.Bytes], 0600)
	out, err := f.invoke(t, "crash-after-attempt-exit", "4", "--resume", "fixture")
	f.stopped(t, out, err, "ledger_rollback", 3)
	if last.Bytes != len(saved) || last.Hash != fmt.Sprintf("%x", sha256.Sum256([]byte(saved))) {
		t.Fatalf("incorrect checkpoint saved with exit status: %+v", last)
	}
}

func TestGateRunRequiresClosureForSuccess(t *testing.T) {
	t.Run("before-receipt", func(t *testing.T) {
		f := newGateRunnerFixture(t, false)
		f.resolveLabels(t)
		out, err := f.invoke(t, "unclosed-success", "4", "--run-id", "fixture")
		path := filepath.Join(f.runDir(t), "receipts", "fixture-candidate-normal-2-1.json")
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("saved a receipt before verifying closure: %v", err)
		}
		f.stopped(t, out, err, "invalid_ledger", 4)
	})
	t.Run("saved-legacy-success", func(t *testing.T) {
		f := newGateRunnerFixture(t, false)
		if out, err := f.invoke(t, "crash-after-receipt", "4", "--run-id", "fixture"); err == nil {
			t.Fatalf("expected interruption, got %q", out)
		}
		run := f.runDir(t)
		path := filepath.Join(run, "receipts", "fixture-base-normal-1-1.json")
		var receipt map[string]json.RawMessage
		if err := json.Unmarshal([]byte(gateFixtureRead(t, path)), &receipt); err != nil {
			t.Fatal(err)
		}
		delete(receipt, "ledger_prefix_bytes")
		delete(receipt, "ledger_prefix_sha256")
		raw, err := json.Marshal(receipt)
		if err != nil {
			t.Fatal(err)
		}
		gateFixtureWrite(t, path, string(raw), 0600)
		record := filepath.Join(run, "run.json")
		legacy, err := exec.Command("jq", "del(.attempts[].ledger_prefix_bytes,.attempts[].ledger_prefix_sha256)", record).Output()
		if err != nil {
			t.Fatal(err)
		}
		gateFixtureWrite(t, record, string(legacy), 0600)
		ledger := filepath.Join(run, "ledgers", "base.jsonl")
		saved := strings.TrimSuffix(gateFixtureRead(t, ledger), "\n")
		last := strings.LastIndexByte(saved, '\n')
		if last < 0 || !strings.Contains(saved[last+1:], `"kind":"close"`) {
			t.Fatal("fixture ledger has no final close")
		}
		gateFixtureWrite(t, ledger, saved[:last+1], 0600)
		out, err := f.invoke(t, "", "4", "--resume", "fixture")
		f.stopped(t, out, err, "invalid_ledger", 1)
	})
}

func TestGateRunUsesRenderedVocabularyDirectory(t *testing.T) {
	for _, mode := range []string{"empty-vocabulary", "absent-vocabulary", "invalid-vocabulary"} {
		t.Run(mode, func(t *testing.T) {
			f := newGateRunnerFixture(t, false)
			out, err := f.invoke(t, mode, "4", "--vocabulary", f.vocab)
			if mode != "absent-vocabulary" {
				f.stopped(t, out, err, "invalid_vocabulary_directory", 0)
				return
			}
			if err != nil {
				t.Fatalf("runner = %q, %v", out, err)
			}
			if got := strings.Fields(gateFixtureRead(t, filepath.Join(f.root, "vocabulary-env"))); len(got) != 0 {
				t.Errorf("unexpected vocabulary directory override: %v", got)
			}
			if got := strings.Fields(gateFixtureRead(t, filepath.Join(f.root, "vocabulary-mounts"))); len(got) != 2 {
				t.Errorf("mounted vocabulary for candidates: %v, want two mounts", got)
			}
		})
	}
}

func TestGateRunPinsConfigBinds(t *testing.T) {
	t.Run("between-launches", func(t *testing.T) {
		f := newGateRunnerFixture(t, false)
		out, err := f.invoke(t, "change-config", "4", "--run-id", "fixture")
		f.stopped(t, out, err, "config_changed", 2)
		raw := gateFixtureRead(t, filepath.Join(f.runDir(t), "run.json"))
		var record struct {
			Bindings struct {
				Binds map[string]string `json:"config_bind_sha256"`
			}
		}
		if err := json.Unmarshal([]byte(raw), &record); err != nil {
			t.Fatal(err)
		}
		for _, arm := range []string{"base", "candidate"} {
			var receipt struct {
				Binds string `json:"config_bind_sha256"`
			}
			path := filepath.Join(f.runDir(t), "receipts", "fixture-"+arm+"-normal-1-1.json")
			if err := json.Unmarshal([]byte(gateFixtureRead(t, path)), &receipt); err != nil ||
				len(receipt.Binds) != 64 || record.Bindings.Binds[arm] != receipt.Binds {
				t.Fatalf("%s bind tree pin = %q, record = %v (%v)", arm, receipt.Binds, record.Bindings.Binds, err)
			}
		}
	})
	t.Run("on-resume", func(t *testing.T) {
		f := newGateRunnerFixture(t, false)
		if out, err := f.invoke(t, "closed-crash", "4", "--vocabulary", f.vocab, "--run-id", "fixture"); err == nil {
			t.Fatalf("expected interruption, got %q", out)
		}
		gateFixtureWrite(t, filepath.Join(f.root, "deploy/box-data", "fixture"), "changed\n", 0600)
		out, err := f.invoke(t, "", "4", "--resume", "fixture")
		f.stopped(t, out, err, "config_changed", 1)
	})
}

func TestGateRunComposeHashMatchesDeploy(t *testing.T) {
	f := newGateRunnerFixture(t, false)
	root := repoRoot(t)
	gateFixtureWrite(t, filepath.Join(f.root, "deploy/aws/box/logging-mode.sh"),
		gateFixtureRead(t, filepath.Join(root, "deploy/aws/box/logging-mode.sh")), 0700)
	f.resolveLabels(t)
	if out, err := f.invoke(t, "absent-vocabulary", "4", "--vocabulary", f.vocab); err != nil {
		t.Fatalf("runner = %q, %v", out, err)
	}
	cmd := exec.Command("make", "--no-print-directory", "-f", filepath.Join(root, "Makefile"), "-f", "-",
		"gate-compose-config", "ENV_FILE="+f.candidateEnv, "PROJECT=fixture",
		"LOGGING_MODE_FILE="+filepath.Join(f.root, "logging.mode"))
	cmd.Dir, cmd.Env = f.root, f.env(t, "absent-vocabulary")
	cmd.Stdin = strings.NewReader("gate-compose-config:\n\t@$(COMPOSE) config --format json\n")
	config, err := cmd.Output()
	if err != nil {
		t.Fatalf("Make Compose fixture failed: %v", err)
	}
	var model struct {
		Services map[string]json.RawMessage
	}
	if err := json.Unmarshal(config, &model); err != nil ||
		bytes.Contains(model.Services["edge"], []byte(`"gkg.edge-config":""`)) {
		t.Fatalf("Make did not supply the edge digest (%v)", err)
	}
	jq := exec.Command("jq", "-ceS", ".services.gkg | objects")
	jq.Stdin = bytes.NewReader(config)
	gkg, err := jq.Output()
	if err != nil {
		t.Fatal(err)
	}
	_, meta := evalgate.ScoreRun(f.manifest, f.runDir(t))
	if want := fmt.Sprintf("%x", sha256.Sum256(gkg)); meta.Candidate.RenderedConfigSHA256 != want {
		t.Fatalf("report hash = %s, Make service hash = %s", meta.Candidate.RenderedConfigSHA256, want)
	}
	f.report(t, "PASS")
}

func TestGateRunRecoversSetupAndPublication(t *testing.T) {
	t.Run("setup", func(t *testing.T) {
		f := newGateRunnerFixture(t, false)
		if out, err := f.invoke(t, "crash-build", "4", "--run-id", "fixture"); err == nil || len(f.launches(t)) != 0 {
			t.Fatalf("setup interruption = %q, %v, launches = %v", out, err, f.launches(t))
		}
		if out, err := f.invoke(t, "", "4", "--resume", "fixture"); err != nil {
			t.Fatalf("setup recovery = %q, %v", out, err)
		}
		if got := strings.Fields(gateFixtureRead(t, filepath.Join(f.root, "builds"))); len(got) != 2 || len(f.launches(t)) != 4 {
			t.Fatalf("recovered build history = %v, launches = %v", got, f.launches(t))
		}
		f.report(t, "NEEDS-LABELS")
	})
	t.Run("terminal-report", func(t *testing.T) {
		f := newGateRunnerFixture(t, false)
		if out, err := f.invoke(t, "crash-after-finalize", "4", "--run-id", "fixture"); err == nil {
			t.Fatalf("expected publication interruption, got %q", out)
		}
		out, err := f.invoke(t, "", "4", "--resume", "fixture")
		f.stopped(t, out, err, "ledger_stop", 1)
	})
	t.Run("terminal-before-finalize", func(t *testing.T) {
		f := newGateRunnerFixture(t, false)
		if out, err := f.invoke(t, "crash-after-terminal-stop", "4", "--run-id", "fixture"); err == nil {
			t.Fatalf("expected terminal stop interruption, got %q", out)
		}
		var record evalgate.RunRecord
		raw := gateFixtureRead(t, filepath.Join(f.runDir(t), "run.json"))
		if err := json.Unmarshal([]byte(raw), &record); err != nil || record.Finalized ||
			record.TerminalFailure == nil || *record.TerminalFailure != "ledger_stop" {
			t.Fatalf("expected terminal stop before finalization: %s (%v)", raw, err)
		}
		out, err := f.invoke(t, "no-setup", "4", "--resume", "fixture")
		f.stopped(t, out, err, "ledger_stop", 1)
	})
}

func TestGateRunPublishesRealPass(t *testing.T) {
	f := newGateRunnerFixture(t, false)
	f.resolveLabels(t)
	if out, err := f.invoke(t, "", "4", "--vocabulary", f.vocab); err != nil {
		t.Fatalf("runner = %q, %v", out, err)
	}
	f.report(t, "PASS")
}

const gateCurlStub = `
[[ "$GKG_GATE_TEST_MODE" != no-setup ]] || exit 99
[[ "$*" != *"$FIXTURE_SECRET"* ]] || exit 99
case "$*" in
  *'/v1/products/stores'*)
    printf '%s\n' '{"active_release_id":null,"stores":[{"store":"fixture","domain":"fixture","seen_seq":0,"snapshot_seq":0,"product_count":1,"edge_count":0,"pushed_at":null,"release_id":null,"materialized_activation_seq":null}]}'
    ;;
  *'/v1/documents'*)
    if [[ "$GKG_GATE_TEST_MODE" == non-idle && "$*" == *status=received* ]]; then
      printf '%s\n' '{"documents":[{"id":"busy","status":"received"}]}'
    else
      printf '%s\n' '{"documents":[]}'
    fi
    ;;
  *) exit 98 ;;
esac
`

const gateMoveStub = `
last=${@: -1}
if [[ "$GKG_GATE_TEST_MODE:$last" == fail-run-record:*/run.json ]]; then exit 1; fi
/bin/mv "$@"
case "$GKG_GATE_TEST_MODE:$last" in
  crash-after-receipt:*/receipts/fixture-base-normal-1-1.json|unclosed-success:*/receipts/fixture-candidate-normal-2-1.json) ;;
  crash-after-finalize:*/run.json)
    jq -e '.finalized' "$last" >/dev/null || exit 0 ;;
  crash-after-terminal-stop:*/run.json)
    jq -e '.terminal_failure=="ledger_stop" and (.finalized|not)' "$last" >/dev/null || exit 0 ;;
  crash-after-missing-attempt-exit:*/run.json)
    jq -e 'any(.attempts[]; .invocation_id=="fixture-base-normal-1-1" and .exit_status==2)' "$last" >/dev/null || exit 0 ;;
  crash-after-attempt-exit:*/run.json)
    [[ ! -e "$GKG_ROOT/crash.once" ]] &&
      jq -e 'any(.attempts[]; .invocation_id=="fixture-base-normal-2-1" and .exit_status==2)' "$last" >/dev/null || exit 0
    touch "$GKG_ROOT/crash.once" ;;
  *) exit 0 ;;
esac
kill -KILL "$PPID"
`

const gateDockerStub = `
[[ "$GKG_GATE_TEST_MODE" != no-setup ]] || exit 99
[[ "$*" != *"$FIXTURE_SECRET"* ]] || exit 99
case "$1" in
  ps)
    [[ "$*" != *'name='* ]] && printf '%s\n' live
    exit 0 ;;
  inspect)
    jq -nc --arg root "$(realpath "$GKG_ROOT")" --arg secret "$FIXTURE_SECRET" '
      [{Image:"sha256:base",Config:{Env:["GKG_API_KEY="+$secret],
        Labels:{"com.docker.compose.project":"fixture","com.docker.compose.project.working_dir":($root+"/deploy")}},Mounts:[
        {Type:"bind",Source:($root+"/labels"),Destination:"/labels",RW:false},
        {Type:"volume",Source:"/unused",Destination:"/var/lib/gkg",RW:true}],
        NetworkSettings:{Networks:{"fixture_default":{}},Ports:{"8080/tcp":[{HostIp:"127.0.0.1",HostPort:"8080"}]}}}]'
    ;;
  compose)
    [[ "$*" == *' config --format json' ]]
    jq -nc --arg root "$(realpath "$GKG_ROOT")" --arg secret "$FIXTURE_SECRET" \
      --arg edge "${EDGE_CONFIG_DIGEST:-}" --arg mode "$GKG_GATE_TEST_MODE" \
      '{services:{edge:{labels:{"gkg.edge-config":$edge}},gkg:{environment:({GKG_API_KEY:$secret} +
        if $mode=="absent-vocabulary" then {}
        elif $mode=="empty-vocabulary" then {GKG_VOCABULARY_DIR:""}
        elif $mode=="invalid-vocabulary" then {GKG_VOCABULARY_DIR:"/etc/gkg/data//vocabulary"}
        else {GKG_VOCABULARY_DIR:"/etc/gkg/data/vocabulary"} end),
       volumes:[{type:"bind",source:($root+"/labels"),target:"/labels",read_only:true},
       {type:"bind",source:($root+"/deploy/box-data"),target:"/etc/gkg/data",read_only:true},
       {type:"volume",source:"state",target:"/var/lib/gkg",read_only:false}]}}}'
    ;;
  build)
    printf 'build\n' >>"$GKG_ROOT/builds"
    if [[ "$GKG_GATE_TEST_MODE" == crash-build ]]; then kill -KILL "$PPID"; fi
    exit 0 ;;
  rm) exit 0 ;;
  image) printf '%s\n' sha256:candidate ;;
  run) shift ;;
  *) exit 97 ;;
esac
[[ "${1:-}" == --name ]] || exit 0
name=$2
shift 2
declare -A sources flags
image=
readonly=
while (($#)); do
  case "$1" in
    --mount)
      value=${2#type=bind,src=}
      source=${value%%,dst=*}
      dest=${value#*,dst=}
      sources[${dest%%,*}]=$source
      [[ "$dest" != /var/lib/gkg* ]] || exit 96
      shift 2 ;;
    --env-file)
      [[ "$2" == /dev/stdin ]]
      env_bytes=$(cat)
      [[ "$env_bytes" == *"GKG_API_KEY=$FIXTURE_SECRET"* ]]
      shift 2 ;;
    --network) [[ "$2" == fixture_default ]]; shift 2 ;;
    --cpus|--memory|--cap-drop|--security-opt|--user|--log-driver) shift 2 ;;
    --read-only) readonly=yes; shift ;;
    --no-healthcheck) shift ;;
    sha256:*) image=$1; shift; break ;;
    *) exit 95 ;;
  esac
done
[[ "$readonly" == yes && "$1" == eval-agent ]]
shift
while (($#)); do
  flags[$1]=$2
  shift 2
done
[[ "${flags[--provider-arm]}" == DS && "${flags[--route]}" == responses ]]
[[ "$name" == "${flags[--run-id]}" ]]
[[ "${flags[--arm]}" == "${image#sha256:}" ]]
[[ -f "${sources[/labels]}/fixture" ]]
if [[ "${flags[--arm]}" == candidate ]]; then
  [[ -f "${sources[/etc/gkg/data]}/fixture" ]]
fi
if [[ "${flags[--arm]}" == candidate && -n "${sources[/etc/gkg/data/vocabulary/fixture.json]:-}" ]]; then
  [[ "$(cat "${sources[/etc/gkg/data/vocabulary/fixture.json]}")" == '{}' ]]
  awk '/^GKG_VOCABULARY_DIR=/ {print}' <<<"$env_bytes" >>"$GKG_ROOT/vocabulary-env"
  printf '%s\n' "$name" >>"$GKG_ROOT/vocabulary-mounts"
fi
out=${sources[${flags[--out]}]}
ledger=${sources[${flags[--ledger]}]}
questions=${sources[${flags[--questions]}]}
printf '%s\n' "$name" >>"$GKG_ROOT/launches"
at=$(date -u +%FT%TZ)
row() {
  jq -nc --arg ts "$at" --arg id "$name" --arg manifest "${flags[--manifest]}"      --arg kind "$1" --argjson fields "$2"      '{ts:$ts,run_id:$id,kind:$kind,family:"A",manifest:$manifest}+$fields' | sed 's/^/ /' >>"$ledger"
}
first=no
if [[ "$(wc -l <"$GKG_ROOT/launches" | tr -d ' ')" == 1 ]]; then first=yes; fi
case "$first:$GKG_GATE_TEST_MODE" in
  yes:pre-open-failure|yes:crash-after-missing-attempt-exit) exit 2 ;;
  yes:truncate-attempt-ledger) initial_bytes=$(wc -c <"$ledger" | tr -d '[:space:]') ;;
esac
if ! grep -Fq "\"run_id\":\"$name\"" "$ledger"; then
  row allot "{\"allotment_usd\":${flags[--allotment]}}"
  if [[ "$first:$GKG_GATE_TEST_MODE" == yes:ledger-stop || "$first:$GKG_GATE_TEST_MODE" == yes:crash-after-finalize ]]; then exit 4; fi
  if [[ "$first:$GKG_GATE_TEST_MODE" == yes:crash-after-terminal-stop ]]; then exit 4; fi
  if [[ "$first:$GKG_GATE_TEST_MODE" == yes:unclosed-crash ]]; then kill -KILL "$PPID"; exit 1; fi
  if [[ "$first:$GKG_GATE_TEST_MODE" == yes:unclosed-failure ]]; then exit 2; fi
  if [[ "$GKG_GATE_TEST_MODE" == crash-after-attempt-exit && "$name" == fixture-base-normal-2-* ]]; then
    jq -en --argjson allot "${flags[--allotment]}" '$allot >= 1.5' >/dev/null || exit 4
    row reserve '{"id":"metered","attempt":1,"reserved_usd":1.5,"settled_usd":null}'
    row settle '{"id":"metered","attempt":1,"reserved_usd":1.5,"settled_usd":1.5}'
    if [[ "$name" == fixture-base-normal-2-1 ]]; then exit 2; fi
  fi
  row reserve '{"id":"q","attempt":1,"reserved_usd":0.02,"settled_usd":null}'
  row settle '{"id":"q","attempt":1,"reserved_usd":0.02,"settled_usd":0.01}'
  if [[ "$first:$GKG_GATE_TEST_MODE" == yes:truncate-attempt-ledger ]]; then
    truncate -s "$initial_bytes" -- "$ledger"
    exit 2
  fi
  if [[ "$first:$GKG_GATE_TEST_MODE" == yes:closed-failure ]]; then
    row close '{}'
    exit 2
  fi
  jq -c --arg arm "${flags[--arm]}" --arg snapshot "${flags[--snapshot]}"     --arg manifest "${flags[--manifest]}" --arg profile "${flags[--history-profile]}" --arg id "$name" \
    --arg user_hash "$(printf First | sha256sum | cut -d' ' -f1)" \
    --arg assistant_hash "$(printf Sample. | sha256sum | cut -d' ' -f1)" '
    {id:.id,route:"responses",arm:$arm,snapshot_id:$snapshot,manifest:$manifest,
     settings_hash:("a"*64),ms:1,http_status:200,pre_cleaning_reply:"Sample.",
     response:{contract:"gkg-answer/2",id:"answer",domain:.domain,status:"completed",output_text:"Sample.",
               products:[{product_id:"p1",title:"Part A"}],alternatives:[],passages:[],
               usage:{input_tokens:1,output_tokens:1,total_tokens:2,steps:1,tool_calls:0,estimated:false}}} as $row |
    if .turns then
      $row+{id:(.id+"#t1"),run_id:$id,turn:1,input:.turns[0],history_profile:$profile,history_window:[],status:"completed"},
      $row+{id:(.id+"#t2"),run_id:$id,turn:2,input:.turns[1],history_profile:$profile,
            history_window:[{role:"user",sha256:$user_hash,bytes:5},{role:"assistant",sha256:$assistant_hash,bytes:7}],status:"completed"}
    else $row end' "$questions" >>"$out"
  if [[ "$GKG_GATE_TEST_MODE:$name" != unclosed-success:fixture-candidate-normal-2-1 ]]; then row close '{}'; fi
fi
if [[ "$GKG_GATE_TEST_MODE:$name" == change-config:fixture-candidate-normal-1-1 ]]; then
  printf 'changed\n' >"${sources[/etc/gkg/data]}/fixture"
fi
if [[ "$first:$GKG_GATE_TEST_MODE" == yes:closed-crash ]]; then
  printf '%s' '{"bad' >>"$out"
  kill -KILL "$PPID"
  exit 1
fi
if [[ "$first:$GKG_GATE_TEST_MODE" == yes:change-vocabulary ]]; then
  printf '%s' tampered > "$(find "$GKG_GATE_ROOT/vocabulary" -name fixture.json)"
fi
`

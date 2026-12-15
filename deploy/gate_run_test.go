package deploy_test

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/alessiosavi/go-knowledge-graph/internal/evalgate"
)

const gateFixtureSecret = "synthetic-secret-never-in-argv"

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
		"docker": gateDockerStub, "curl": gateCurlStub, "gkg": gateScorerStub,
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
	cmd.Env = append(minimalEnv(), "PATH="+f.bin+":"+os.Getenv("PATH"), "GKG_ROOT="+f.root,
		"GKG_GATE_ROOT="+f.gate, "GKG_GATE_TEST_MODE="+mode, "FIXTURE_SECRET="+gateFixtureSecret,
		"LOGGING_MODE_FILE="+filepath.Join(f.root, "logging.mode"))
	out, err := cmd.CombinedOutput()
	if strings.Contains(string(out), gateFixtureSecret) {
		t.Fatal("runner leaked environment value")
	}
	return string(out), err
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
	for _, name := range []string{"report.json", "report.md"} {
		if got := gateFixtureRead(t, filepath.Join(dir, name)); !strings.Contains(got, want) {
			t.Fatalf("published %s = %q, want %s", name, got, want)
		}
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
			if err == nil || !strings.Contains(out, tc.message) || len(f.launches(t)) != 0 {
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
					if err := json.Unmarshal([]byte(raw), &receipt); err != nil || receipt.HistoryProfile != profile ||
						receipt.VocabularySHA256 != fmt.Sprintf("%x", sha256.Sum256([]byte("{}\n"))) {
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
			_, err := f.invoke(t, tc.mode, "4")
			run := f.runDir(t)
			if tc.mode == "unclosed-crash" {
				if err == nil {
					t.Fatal("expected interruption")
				}
				f.invoke(t, "", "4", "--resume", filepath.Base(run))
			}
			if got := f.launches(t); len(got) != 1 {
				t.Fatalf("launches after failure: %v", got)
			}
			var record evalgate.RunRecord
			if raw := gateFixtureRead(t, filepath.Join(run, "run.json")); json.Unmarshal([]byte(raw), &record) != nil ||
				!record.Finalized || record.TerminalFailure == nil || *record.TerminalFailure != tc.failure {
				t.Fatalf("run record = %s", raw)
			}
			f.report(t, "INCOMPLETE")
			if out, err := f.invoke(t, "", "4", "--resume", filepath.Base(run)); err == nil {
				t.Fatalf("resumed terminal run: %s", out)
			}
		})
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
			if err == nil || !strings.Contains(out, "digest") || len(f.launches(t)) != 1 {
				t.Fatalf("digest refusal = %q, %v, launches = %v", out, err, f.launches(t))
			}
		})
	}
}

const gateCurlStub = `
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

const gateScorerStub = `
[[ "$1 $2 $3 $5 $7" == 'eval-gate score --manifest --run --out' ]]
status=NEEDS-LABELS
jq -e '.terminal_failure != null' "$6/run.json" >/dev/null && status=INCOMPLETE
mkdir -p "$8"
printf '{"status":"%s"}\n' "$status" >"$8/report.json"
printf '%s\n' "$status" >"$8/report.md"
printf '%s\n' "$status"
`

const gateDockerStub = `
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
    jq -nc --arg root "$(realpath "$GKG_ROOT")" --arg secret "$FIXTURE_SECRET"        '{services:{gkg:{environment:{GKG_API_KEY:$secret,GKG_VOCABULARY_DIR:"/etc/gkg/data/vocabulary"},
       volumes:[{type:"bind",source:($root+"/labels"),target:"/labels",read_only:true},
       {type:"bind",source:($root+"/deploy/box-data"),target:"/etc/gkg/data",read_only:true},
       {type:"volume",source:"state",target:"/var/lib/gkg",read_only:false}]}}}'
    ;;
  build|rm) exit 0 ;;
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
if [[ "${flags[--arm]}" == candidate && -n "${sources[/etc/gkg/data/vocabulary/fixture.json]:-}" ]]; then
  [[ "$(cat "${sources[/etc/gkg/data/vocabulary/fixture.json]}")" == '{}' ]]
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
if ! grep -Fq "\"run_id\":\"$name\"" "$ledger"; then
  row allot "{\"allotment_usd\":${flags[--allotment]}}"
  if [[ "$first:$GKG_GATE_TEST_MODE" == yes:ledger-stop ]]; then exit 4; fi
  if [[ "$first:$GKG_GATE_TEST_MODE" == yes:unclosed-crash ]]; then kill -KILL "$PPID"; exit 1; fi
  if [[ "$first:$GKG_GATE_TEST_MODE" == yes:unclosed-failure ]]; then exit 2; fi
  row reserve '{"id":"q","attempt":1,"reserved_usd":0.02,"settled_usd":null}'
  row settle '{"id":"q","attempt":1,"reserved_usd":0.02,"settled_usd":0.01}'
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
               usage:{input_tokens:1,output_tokens:1,total_tokens:2}}} as $row |
    if .turns then
      $row+{id:(.id+"#t1"),run_id:$id,turn:1,input:.turns[0],history_profile:$profile,history_window:[],status:"completed"},
      $row+{id:(.id+"#t2"),run_id:$id,turn:2,input:.turns[1],history_profile:$profile,
            history_window:[{role:"user",sha256:$user_hash,bytes:5},{role:"assistant",sha256:$assistant_hash,bytes:7}],status:"completed"}
    else $row end' "$questions" >>"$out"
  row close '{}'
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

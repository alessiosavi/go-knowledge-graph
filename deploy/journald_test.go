package deploy_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func TestJournaldDropInAndTimestamp(t *testing.T) {
	h := newAWS(t)
	conf := filepath.Join(h.dir, "journal-config")
	h.env = append(h.env, "GKG_JOURNALD_CONF_DIR="+conf)
	envFile := filepath.Join(h.dir, "runtime.env")
	h.write("runtime.env", "GKG_LOG_DRIVER=journald\n")

	const stamp = "2026-01-02T03:04:05+0000\n"
	const dropIn = "[Journal]\nStorage=persistent\nMaxRetentionSec=30day\nSystemMaxUse=2G\nRateLimitIntervalSec=30s\nRateLimitBurst=20000\n"
	for i := 0; i < 2; i++ {
		if got := h.ok("box/journald.sh", envFile); got != stamp {
			t.Error("retention probe must output only the oldest timestamp")
		}
		if got := h.read("journal-config/50-gkg.conf"); got != dropIn {
			t.Errorf("drop-in = %q, want %q", got, dropIn)
		}
	}
	const restart = "systemctl restart systemd-journald.service"
	if h.count(restart) != 1 || h.count("journalctl --flush") != 2 {
		t.Fatal("an unchanged drop-in should flush without restarting")
	}

	h.write("runtime.env", "GKG_LOG_DRIVER='journald' # fixture\nGKG_JOURNAL_MAX_USE=4G\nGKG_JOURNAL_RATE_BURST=35000\n")
	h.ok("box/journald.sh", envFile)
	want := strings.NewReplacer("2G", "4G", "20000", "35000").Replace(dropIn)
	if got := h.read("journal-config/50-gkg.conf"); got != want || h.count(restart) != 2 {
		t.Fatalf("changed settings were not applied: %q", got)
	}

	h.mode("journal-restart-fail")
	h.write("runtime.env", "GKG_LOG_DRIVER=journald\nGKG_JOURNAL_MAX_USE=3G\n")
	if _, code := h.run("box/journald.sh", envFile); code == 0 {
		t.Fatal("an unsuccessful journal restart must fail setup")
	}
	h.ok("box/journald.sh", envFile)
	if h.count(restart) != 4 {
		t.Fatal("retry must restart with the already-published drop-in")
	}
}

func TestAWSBoxJournaldFromFetchedEnv(t *testing.T) {
	for _, task := range []string{"bootstrap", "deploy"} {
		t.Run(task, func(t *testing.T) {
			h := newAWS(t)
			if task == "deploy" {
				h.write("repo/.deployed-sha", "prev123\n")
			}
			h.env = append(h.env, "GKG_JOURNALD_CONF_DIR="+filepath.Join(h.dir, "journal-config"),
				"STUB_BOX_LOG_SETTINGS=GKG_LOG_DRIVER=journald\nGKG_JOURNAL_MAX_USE=4G\nGKG_JOURNAL_RATE_BURST=35000\n")
			out := h.ok("box/"+task+".sh", "next123")
			if strings.Contains(out, "synthetic journal payload") {
				t.Fatal("box script exposed journal text")
			}
			if got := h.read("journal-config/50-gkg.conf"); !strings.Contains(got, "SystemMaxUse=4G\n") || !strings.Contains(got, "RateLimitBurst=35000\n") {
				t.Fatalf("journal was not configured from fetched settings: %q", got)
			}
			flushed := false
			for _, call := range h.calls() {
				line := strings.Join(call, " ")
				if line == "journalctl --flush" {
					flushed = true
				}
				if strings.HasPrefix(line, "make up") && !flushed {
					t.Fatal("stack started before journal was flushed")
				}
			}
			if task == "deploy" && h.count("-f deploy/compose.journald.yml run --rm -T --no-deps gkg preflight") != 1 {
				t.Fatal("preflight did not use the journald override")
			}
		})
	}
}

func TestAWSDeployRevisionBeforeJournald(t *testing.T) {
	h := newAWS(t)
	h.write("repo/.deployed-sha", "prev123\n")
	h.mode("before-journald")
	h.ok("box/deploy.sh", "old123")
	if h.count("journalctl") != 0 || h.count("make up") != 1 {
		t.Fatal("deploy of an older revision should start the stack without journal setup")
	}
}

const (
	journalOverride = "-f deploy/compose.journald.yml"
	journalSettings = "GKG_LOG_DRIVER=journald\nGKG_JOURNAL_MAX_USE=4G\nGKG_JOURNAL_RATE_BURST=35000\n"
)

func TestAWSDeployRestoresLogDriverAtRollbackAndCachedBoot(t *testing.T) {
	const fileSettings = "GKG_LOG_DRIVER=json-file\n"
	for _, tc := range []struct {
		name, previous, staged, fail string
	}{
		{"enable", fileSettings, journalSettings, "--build"},
		{"disable", journalSettings, fileSettings, "--build"},
		{"build", journalSettings, fileSettings, "build"},
		{"partial-secret-fetch", journalSettings, fileSettings, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newJournaldBox(t)
			h.env = append(h.env, "STUB_BOX_LOG_SETTINGS="+tc.staged, "FAIL_COMPOSE_ARG="+tc.fail)
			if tc.fail == "" {
				h.mode("optional-error")
			}
			previous := "MEMGRAPH_PASSWORD=previous-fixture\nGKG_API_KEY=previous-fixture\n" + tc.previous
			h.write("repo/.env", previous)
			if tc.previous == journalSettings {
				h.ok("box/journald.sh", ".env")
			}

			_, code := h.run("box/deploy.sh", "next123")
			if code == 0 || h.read("repo/.deployed-sha") != "prev123\n" {
				t.Fatal("the failed deployment must preserve the previous revision")
			}
			if got := h.read("repo/.env"); got != previous {
				t.Error("the complete previous environment must be restored")
			}
			h.private("repo/.env")
			beforeBoot := h.read("compose-calls")
			if tc.fail == "--build" {
				var starts []string
				for _, call := range strings.Split(beforeBoot, "\n") {
					if strings.Contains(call, " up -d ") {
						starts = append(starts, call)
					}
				}
				if len(starts) != 2 || strings.Contains(starts[0], journalOverride) != (tc.staged == journalSettings) ||
					strings.Contains(starts[1], journalOverride) != (tc.previous == journalSettings) {
					t.Error("rollback must start the previous driver after the target startup fails")
				}
			}
			runBoxMake(t, h, "up-cached")
			boot := strings.TrimPrefix(h.read("compose-calls"), beforeBoot)
			if !strings.Contains(boot, "--no-build --pull never") ||
				strings.Contains(boot, journalOverride) != (tc.previous == journalSettings) {
				t.Fatal("cached boot must select the restored driver")
			}
		})
	}
}

func TestAWSLegacyUpgradeCannotEnableJournaldBeforeHostSetup(t *testing.T) {
	h := newJournaldBox(t)
	h.env = append(h.env, "STUB_BOX_LOG_SETTINGS="+journalSettings)
	h.write("repo/.env", "GKG_LOG_DRIVER=json-file\n")
	h.write("repo/deploy/aws/box/deploy.sh", legacyJournaldFixture(t, "deploy.sh"))
	h.write("legacy.mk", legacyJournaldFixture(t, "Makefile"))
	// Checkout of the target leaves the current Makefile in place. Rollback
	// replaces it with the pinned pre-journald commands.
	writeJournaldExecutable(t, filepath.Join(h.bin, "git"), `#!/bin/sh
case "$1" in
  fetch) exit 0 ;;
  rev-parse) printf '%s\n' next123 ;;
  checkout) [ "$3" != prev123 ] || /bin/cp "$STUB_DIR/legacy.mk" "$GKG_ROOT/Makefile" ;;
  *) exit 99 ;;
esac
`)
	_, code := h.run("box/deploy.sh", "next123")
	if code == 0 || h.read("repo/.deployed-sha") != "prev123\n" {
		t.Fatal("the legacy deploy entry must fail and retain the previous SHA")
	}
	beforeBoot := h.read("compose-calls")
	if strings.Contains(beforeBoot, " up -d ") || strings.Contains(beforeBoot, journalOverride) {
		t.Fatal("only the legacy rollback build may reach Compose")
	}
	runBoxMake(t, h, "up-cached")
	boot := strings.TrimPrefix(h.read("compose-calls"), beforeBoot)
	if !strings.Contains(boot, "--no-build --pull never") || strings.Contains(boot, journalOverride) {
		t.Fatal("the legacy revision must still boot with its default driver")
	}
}

func TestAWSDeployLegacyTargetRejectsJournald(t *testing.T) {
	h := newAWS(t)
	h.write("repo/.deployed-sha", "prev123\n")
	h.write("runtime.env", "GKG_LOG_DRIVER=json-file\n")
	h.env = append(h.env, "STUB_BOX_LOG_SETTINGS="+journalSettings)
	h.mode("before-journald")
	_, code := h.run("box/deploy.sh", "old123")
	if code == 0 || h.count("make build") != 0 || h.count("make up") != 0 || h.read("repo/.deployed-sha") != "prev123\n" {
		t.Fatal("an explicit journald setting must reject a legacy target before build or startup")
	}
}

func TestJournaldStartupRequiresHostDropIn(t *testing.T) {
	h := newJournaldBox(t)
	h.write("repo/.env", journalSettings)
	h.write("repo/deploy/edge/htpasswd", "fixture:synthetic\n")
	for _, target := range []string{"up", "up-cached", "build"} {
		t.Run(target, func(t *testing.T) {
			cmd := boxMake(h, target)
			out, err := cmd.CombinedOutput()
			if err == nil || !bytes.Contains(out, []byte("50-gkg.conf")) || h.read("compose-calls") != "" {
				t.Fatal("missing host drop-in must stop Make before Compose and name the missing file")
			}
		})
	}
}

func TestJournaldDefaultStartParity(t *testing.T) {
	h := newJournaldBox(t)
	h.write("repo/legacy.mk", legacyJournaldFixture(t, "Makefile"))
	for _, driver := range []string{"", "GKG_LOG_DRIVER=json-file\n"} {
		h.write("repo/.env", driver)
		for _, target := range []string{"up", "up-cached", "build"} {
			old := runBoxMake(t, h, "-n", "-f", "legacy.mk", target)
			got := runBoxMake(t, h, "-n", target)
			if got != old || strings.Contains(got, journalOverride) {
				t.Errorf("%s default dry-run differs from the pinned legacy recipe", target)
			}
		}
	}
}

func TestAWSBoxEnvPreservesJournaldSettings(t *testing.T) {
	h := newAWS(t)
	h.write("secrets.env", "GKG_LOG_DRIVER=json-file\nGKG_JOURNAL_MAX_USE=2G\nGKG_JOURNAL_RATE_BURST=20000\n")
	for _, tc := range []struct{ name, source, want string }{
		{"source-enables", journalSettings, journalSettings},
		{"source-omits", "# provider rotation\n", journalSettings},
		{"source-disables", "GKG_LOG_DRIVER=json-file\n", strings.Replace(journalSettings, "journald", "json-file", 1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h.write("source.env", tc.source)
			h.ok("make-box-env.sh")
			var settings []string
			for _, line := range strings.Split(h.read("secrets.env"), "\n") {
				if strings.HasPrefix(line, "GKG_LOG_DRIVER=") || strings.HasPrefix(line, "GKG_JOURNAL_") {
					settings = append(settings, line)
				}
			}
			want := strings.Fields(tc.want)
			slices.Sort(settings)
			slices.Sort(want)
			if !slices.Equal(settings, want) {
				t.Error("box env must apply source settings and preserve omitted settings")
			}
		})
	}
}

func TestJournaldSelectorErrorsStopMake(t *testing.T) {
	for _, tc := range []struct{ name, setting, diagnostic string }{
		{"selector-exit", "GKG_LOG_DRIVER=journald\n", "journal"},
		{"interpolation", "GKG_LOG_DRIVER=${JOURNAL_DRIVER:-journald}\n", "GKG_LOG_DRIVER"},
		{"colon-syntax", "GKG_LOG_DRIVER: journald\n", "GKG_LOG_DRIVER"},
		{"multiline", "GKG_LOG_DRIVER='journal\nd'\n", "GKG_LOG_DRIVER"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newJournaldBox(t)
			h.write("repo/.env", tc.setting)
			h.write("repo/deploy/edge/htpasswd", "fixture:synthetic\n")
			if tc.name == "selector-exit" {
				h.write("repo/deploy/aws/box/journald.sh", "exit 74\n")
			}
			for _, target := range []string{"up", "up-cached"} {
				cmd := boxMake(h, target)
				out, err := cmd.CombinedOutput()
				if err == nil || !bytes.Contains(out, []byte(tc.diagnostic)) || h.read("compose-calls") != "" {
					t.Errorf("%s must fail with a diagnostic before invoking Compose", target)
				}
			}
		})
	}
}

func TestJournaldProbeReportsReadFailure(t *testing.T) {
	h := newJournaldBox(t)
	h.write("repo/.env", journalSettings)
	writeJournaldExecutable(t, filepath.Join(h.bin, "journalctl"), `#!/bin/sh
[ "$1" != --flush ] || exit 0
printf '%s\n' '2026-01-02T03:04:05+0000 private journal payload'
printf '%s\n' 'private journal read error' >&2
exit 74
`)
	var stdout, stderr bytes.Buffer
	if code := h.runWithOutput(&stdout, &stderr, "box/journald.sh", ".env"); code == 0 ||
		stdout.Len() != 0 || stderr.String() != "gkg-box: journal read failed\n" {
		t.Fatal("a failed journal read must report only a sanitized error and exit nonzero")
	}
}

func newJournaldBox(t *testing.T) *awsHarness {
	t.Helper()
	h := newAWS(t)
	makePath, err := exec.LookPath("make")
	if err != nil {
		t.Fatal(err)
	}
	h.env = append(h.env, "REAL_MAKE="+makePath, "GKG_ENV_FILE=", "GKG_JOURNALD_CONF_DIR="+filepath.Join(h.dir, "journal-config"))
	h.write("repo/.deployed-sha", "prev123\n")
	h.write("repo/scripts/repo-modes.sh", "exit 0\n")
	if err := os.MkdirAll(filepath.Join(h.root, "deploy/edge"), 0700); err != nil {
		t.Fatal(err)
	}
	writeJournaldExecutable(t, filepath.Join(h.bin, "make"), `#!/bin/sh
exec "$REAL_MAKE" DOCKER="$STUB_DIR/bin/compose-fixture" "$@"
`)
	writeJournaldExecutable(t, filepath.Join(h.bin, "compose-fixture"), `#!/bin/sh
printf '%s\n' "$*" >>"$STUB_DIR/compose-calls"
for arg do
  if [ "$arg" = "${FAIL_COMPOSE_ARG:-}" ] && [ ! -f "$STUB_DIR/compose-failed" ]; then
    : >"$STUB_DIR/compose-failed"
    exit 74
  fi
done
`)
	return h
}

func legacyJournaldFixture(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(repoRoot(t), "deploy/testdata/legacy-journald", name))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func boxMake(h *awsHarness, args ...string) *exec.Cmd {
	cmd := exec.Command(filepath.Join(h.bin, "make"), args...)
	cmd.Dir, cmd.Env = h.root, h.env
	return cmd
}

func runBoxMake(t *testing.T, h *awsHarness, args ...string) string {
	t.Helper()
	out, err := boxMake(h, args...).CombinedOutput()
	if err != nil {
		t.Fatalf("make %v failed: %v\n%s", args, err, out)
	}
	return string(out)
}

func writeJournaldExecutable(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0700); err != nil {
		t.Fatal(err)
	}
}

func TestJournalRecipes(t *testing.T) {
	jq, err := exec.LookPath("jq")
	if err != nil {
		t.Skip("jq unavailable")
	}
	root := repoRoot(t)
	doc, err := os.ReadFile(filepath.Join(root, "USAGE.md"))
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	if err := os.Symlink(jq, filepath.Join(bin, "jq")); err != nil {
		t.Fatal(err)
	}
	// Simulate the box journal interface. The mixed fixture falls within the
	// window and the recipes consume its real journalctl -o cat representation.
	stub := `#!/bin/sh
[ "$*" = 'journalctl CONTAINER_TAG=gkg --since 2026-01-02 --until 2026-01-04 --no-pager -o cat' ] || exit 73
[ "${JOURNAL_READ_FAIL:-}" != yes ] || exit 74
exec /bin/cat "$JOURNAL_FIXTURE"
`
	if err := os.WriteFile(filepath.Join(bin, "sudo"), []byte(stub), 0700); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, heading, ask, want string }{
		{"J2ByID", "#### J2 ", "ask-002", `[{"time":"2026-01-02T09:00:00Z","msg":"agent ask","kind":"create","ask_id":"ask-002","outcome":"answered","warnings":["budget_final","truncated"],"cards":[]}]`},
		{"J2ByWindow", "#### J2 ", "", ""},
		{"J3DailyCounts", "#### J3 ", "", `[[
  {"day":"2026-01-02","outcomes":{"answered":2,"timeout":1},"warnings":{"budget_final":2,"truncated":1},"zero_card_answers":1},
  {"day":"2026-01-03","outcomes":{"truncated":1},"warnings":{"truncated":1},"zero_card_answers":1}
]]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, section, ok := strings.Cut(string(doc), tc.heading)
			_, code, fenced := strings.Cut(section, "```sh\n")
			code, _, closed := strings.Cut(code, "\n```")
			if !ok || !fenced || !closed {
				t.Fatalf("missing shell recipe for %s", tc.name)
			}
			env := []string{"PATH=" + bin, "JOURNAL_FIXTURE=" + filepath.Join(root, "deploy/testdata/journal-mixed.txt"),
				"since=2026-01-02", "until=2026-01-04", "ask_id=" + tc.ask}
			t.Run("read-failure", func(t *testing.T) {
				cmd := exec.Command("/bin/bash", "-c", code)
				cmd.Env = append(env, "JOURNAL_READ_FAIL=yes")
				var exited *exec.ExitError
				if err := cmd.Run(); !errors.As(err, &exited) || exited.ExitCode() != 74 {
					t.Errorf("the published command must propagate the journal read failure (got %v)", err)
				}
			})
			cmd := exec.Command("/bin/bash", "-c", code)
			cmd.Env = env
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("recipe failed: %v", err)
			}
			decoder := json.NewDecoder(strings.NewReader(string(out)))
			var records []any
			for decoder.More() {
				var record any
				if err := decoder.Decode(&record); err != nil {
					t.Fatal(err)
				}
				records = append(records, record)
			}
			if tc.name == "J2ByWindow" {
				var ids []string
				for _, record := range records {
					ids = append(ids, record.(map[string]any)["ask_id"].(string))
				}
				wantIDs := []string{"ask-001", "ask-002", "ask-003", "ask-004", "ask-005"}
				if !reflect.DeepEqual(ids, wantIDs) {
					t.Errorf("window ask IDs = %v, want %v", ids, wantIDs)
				}
				return
			}
			var want []any
			if err := json.Unmarshal([]byte(tc.want), &want); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(records, want) {
				t.Error("recipe output differs from expected records")
			}
		})
	}
}

package deploy_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestJournaldDropInAndTimestamp(t *testing.T) {
	h := newJournaldBox(t)

	const stamp = "2026-01-02T03:04:05+0000\n"
	const dropIn = "[Journal]\nStorage=persistent\nMaxRetentionSec=30day\nSystemMaxUse=2G\nRateLimitIntervalSec=30s\nRateLimitBurst=20000\n"
	for i := 0; i < 2; i++ {
		if got := h.ok("box/journald.sh", "2G", "20000"); got != stamp {
			t.Error("retention probe must output only the oldest timestamp")
		}
		if got := h.read("journal-config/50-gkg.conf"); got != dropIn {
			t.Errorf("drop-in = %q, want %q", got, dropIn)
		}
	}
	const restart = "systemctl restart systemd-journald.service"
	if h.count(restart) != 2 || h.count("journalctl --flush") != 2 {
		t.Fatal("every run must restart journald and flush, also with an unchanged drop-in")
	}
	if _, err := os.Stat(filepath.Join(h.root, "logging.mode")); !os.IsNotExist(err) {
		t.Fatal("configuring host limits must leave the mode file absent")
	}

	h.ok("box/journald.sh", "4G", "35000")
	want := strings.NewReplacer("2G", "4G", "20000", "35000").Replace(dropIn)
	if got := h.read("journal-config/50-gkg.conf"); got != want || h.count(restart) != 3 {
		t.Fatalf("changed settings were not applied: %q", got)
	}
}

func TestJournaldSetupRejectsInvalidLimits(t *testing.T) {
	h := newJournaldBox(t)
	for _, args := range [][]string{
		{}, {"2G"}, {"2G", "20000", "extra"}, {"", "20000"}, {"2G", ""},
		{"2G\nStorage=volatile", "20000"}, {"2G", "20000\nStorage=volatile"},
	} {
		if out, code := h.run("box/journald.sh", args...); code == 0 || !strings.Contains(out, "gkg-box:") {
			t.Errorf("invalid setup arguments must fail with a diagnostic (argument count %d)", len(args))
		}
	}
	if h.read("journal-config/50-gkg.conf") != "" || h.count("journalctl") != 0 || h.count("systemctl restart") != 0 {
		t.Fatal("invalid arguments must fail before configuring the host journal")
	}
}

func TestAWSBoxUsesOperatorLoggingMode(t *testing.T) {
	for _, task := range []string{"bootstrap", "deploy"} {
		t.Run(task, func(t *testing.T) {
			h := newJournaldBox(t)
			if task == "bootstrap" {
				if err := os.Remove(filepath.Join(h.root, ".deployed-sha")); err != nil {
					t.Fatal(err)
				}
			}
			h.ok("box/journald.sh", "4G", "35000")
			const mode = "journald\n"
			h.write("repo/logging.mode", mode)
			dropIn := h.read("journal-config/50-gkg.conf")
			alternate := filepath.Join(h.dir, "alternate.env")
			h.env = append(h.env, "GKG_ENV_FILE="+alternate)
			h.env = append(h.env, "STUB_BOX_LOG_SETTINGS=GKG_LOG_DRIVER=json-file\nGKG_JOURNAL_MAX_USE=2G\nGKG_JOURNAL_RATE_BURST=20000\n")
			out := h.ok("box/"+task+".sh", "next123")
			if strings.Contains(out, "2026-01-02T03:04:05+0000") || h.count("journalctl --flush") != 1 {
				t.Fatal("the stack operation must leave journal setup to the operator")
			}
			if h.read("repo/logging.mode") != mode || h.read("journal-config/50-gkg.conf") != dropIn {
				t.Fatal("the stack operation and secret fetch must preserve host logging configuration")
			}
			if !strings.Contains(h.read("compose-calls"), "--env-file "+alternate+" -f deploy/docker-compose.yml "+journalOverride+" up -d ") {
				t.Fatal("startup did not use the operator's logging mode and alternate env file")
			}
			if task == "deploy" && h.count(journalOverride+" run --rm -T --no-deps gkg preflight") != 1 {
				t.Fatal("preflight did not use the journald override")
			}
		})
	}
}

const journalOverride = "-f deploy/compose.journald.yml"

func TestAWSDeployRollbackKeepsOperatorLoggingMode(t *testing.T) {
	for _, tc := range []struct {
		name, mode, fail string
	}{
		{"journald-startup", "journald", "--build"},
		{"json-file-startup", "json-file", "--build"},
		{"build", "journald", "build"},
		{"partial-secret-fetch", "journald", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newJournaldBox(t)
			h.env = append(h.env, "FAIL_COMPOSE_ARG="+tc.fail)
			if tc.fail == "" {
				h.mode("optional-error")
			}
			const previous = "MEMGRAPH_PASSWORD=previous-fixture\nGKG_API_KEY=previous-fixture\n"
			h.write("repo/.env", previous)
			h.write("repo/logging.mode", tc.mode+"\n")
			journal := tc.mode == "journald"
			if journal {
				h.ok("box/journald.sh", "4G", "35000")
			}
			dropIn := h.read("journal-config/50-gkg.conf")

			_, code := h.run("box/deploy.sh", "next123")
			if code == 0 || h.read("repo/.deployed-sha") != "prev123\n" {
				t.Fatal("the failed deployment must preserve the previous revision")
			}
			if h.read("repo/.env") == previous {
				t.Error("post-fetch rollback must follow the legacy environment behavior")
			}
			h.private("repo/.env")
			if h.read("repo/logging.mode") != tc.mode+"\n" || h.read("journal-config/50-gkg.conf") != dropIn {
				t.Fatal("a failed deployment must preserve the operator's mode and host limits")
			}
			beforeBoot := h.read("compose-calls")
			if tc.fail == "--build" {
				starts := 0
				for _, call := range strings.Split(beforeBoot, "\n") {
					if strings.Contains(call, " up -d ") {
						starts++
						if strings.Contains(call, journalOverride) != journal {
							t.Error("target and rollback startup must use the operator's logging mode")
						}
					}
				}
				if starts != 2 {
					t.Fatal("rollback must start the previous revision after target startup fails")
				}
			}
			runBoxMake(t, h, "up-cached")
			boot := strings.TrimPrefix(h.read("compose-calls"), beforeBoot)
			if !strings.Contains(boot, "--no-build --pull never") ||
				strings.Contains(boot, journalOverride) != journal {
				t.Fatal("cached boot must use the operator's logging mode after rollback")
			}
		})
	}
}

const volatileJournalWarning = "gkg-box: warning: logs go to the volatile journal until deploy/aws/box/journald.sh is run\n"
const legacyRollbackWarning = "gkg-box: warning: rollback revision lacks logging.mode support; logs fall back to json-file until the next deploy\n"
const legacyTargetWarning = "gkg-box: warning: selected revision lacks journald support; logs use json-file\n"

func TestAWSDeployRollbackToLegacyWarnsAndRestarts(t *testing.T) {
	h := newJournaldBox(t)
	h.write("repo/logging.mode", "journald\n")
	h.ok("box/journald.sh", "2G", "20000")
	h.env = append(h.env, "FAIL_COMPOSE_ARG=--build")
	useLegacyJournaldRevision(t, h, "prev123")

	var stdout, stderr bytes.Buffer
	code := h.runWithOutput(&stdout, &stderr, "box/deploy.sh", "next123")
	if code != 1 || stdout.Len() != 0 ||
		stderr.String() != legacyRollbackWarning+"gkg-box: stack startup failed; previous revision restored (private diagnostics withheld)\n" {
		t.Fatal("a failed deploy must warn and report successful rollback to the legacy revision")
	}
	if h.read("repo/.deployed-sha") != "prev123\n" || h.read("repo/logging.mode") != "journald\n" {
		t.Fatal("rollback must preserve both the previous SHA and the operator's mode")
	}
	var starts []string
	for _, call := range strings.Split(h.read("compose-calls"), "\n") {
		if strings.Contains(call, " up -d ") {
			starts = append(starts, call)
		}
	}
	if len(starts) != 2 || !strings.Contains(starts[0], journalOverride) || strings.Contains(starts[1], journalOverride) {
		t.Fatal("target startup must use journald and legacy rollback must start with json-file")
	}
	beforeBoot := h.read("compose-calls")
	runBoxMake(t, h, "up-cached")
	if boot := strings.TrimPrefix(h.read("compose-calls"), beforeBoot); !strings.Contains(boot, "--no-build --pull never") || strings.Contains(boot, journalOverride) {
		t.Fatal("the legacy revision must still boot with its default driver")
	}
}

func TestAWSDeployLegacyTargetStartsWithDefaultDriver(t *testing.T) {
	for _, tc := range []struct {
		name, mode string
		dropIn     bool
	}{
		{"absent", "", false},
		{"json-file", "json-file", false},
		{"journald", "journald", true},
		{"journald-without-drop-in", "journald", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newJournaldBox(t)
			if tc.mode != "" {
				h.write("repo/logging.mode", tc.mode+"\n")
			}
			if tc.dropIn {
				h.write("journal-config/50-gkg.conf", "[Journal]\nStorage=persistent\n")
			}
			useLegacyJournaldRevision(t, h, "old123")
			var stdout, stderr bytes.Buffer
			wantWarning := ""
			if tc.mode == "journald" {
				wantWarning = legacyTargetWarning
			}
			if code := h.runWithOutput(&stdout, &stderr, "box/deploy.sh", "old123"); code != 0 ||
				stdout.String() != "old123\n" || stderr.String() != wantWarning {
				t.Errorf("legacy deploy exit %d, stderr %q, want exit 0 and stderr %q", code, stderr.String(), wantWarning)
			}
			if calls := h.read("compose-calls"); !strings.Contains(calls, "--env-file .env -f deploy/docker-compose.yml up -d ") ||
				h.count("gkg preflight") != 1 || h.count(journalOverride) != 0 || h.count("journalctl") != 0 ||
				h.read("repo/.deployed-sha") != "old123\n" {
				t.Fatal("deploy must start a legacy target with its default driver")
			}
		})
	}
}

func TestAWSDeployWarnsWhenDropInIsRemovedDuringBuild(t *testing.T) {
	h := newJournaldBox(t)
	h.write("repo/logging.mode", "journald\n")
	h.write("journal-config/50-gkg.conf", "[Journal]\nStorage=persistent\n")
	h.env = append(h.env, "REMOVE_DROP_IN_ON_BUILD=1")
	var stdout, stderr bytes.Buffer
	if code := h.runWithOutput(&stdout, &stderr, "box/deploy.sh", "next123"); code != 0 ||
		stdout.String() != "abc123\n" || stderr.String() != volatileJournalWarning {
		t.Errorf("deploy after drop-in removal exit %d, stderr %q, want exit 0 and one volatile-journal warning", code, stderr.String())
	}
	if _, err := os.Stat(filepath.Join(h.dir, "journal-config/50-gkg.conf")); !os.IsNotExist(err) ||
		strings.Count(h.read("compose-calls"), journalOverride+" up -d ") != 1 {
		t.Fatal("the fixture must remove the drop-in during the build and deploy must start with journald once")
	}
}

func TestJournaldStartupWarnsWithoutHostDropIn(t *testing.T) {
	for _, targets := range [][]string{{"up"}, {"up-cached"}, {"restart"}, {"up", "up-cached"}} {
		t.Run(strings.Join(targets, "+"), func(t *testing.T) {
			h := newJournaldBox(t)
			h.write("repo/logging.mode", "journald\n")
			h.write("repo/.env", "MEMGRAPH_PASSWORD=fixture\n")
			h.write("repo/deploy/edge/htpasswd", "fixture:synthetic\n")
			cmd := boxMake(h, targets...)
			var stdout, stderr bytes.Buffer
			cmd.Stdout, cmd.Stderr = &stdout, &stderr
			if err := cmd.Run(); err != nil || stdout.Len() != 0 || stderr.String() != volatileJournalWarning ||
				strings.Count(h.read("compose-calls"), journalOverride) != len(targets) {
				t.Fatalf("make %v must warn once on stderr and run Compose with journald: %v, %q", targets, err, stderr.String())
			}
		})
	}
	for _, task := range []string{"deploy", "bootstrap"} {
		t.Run(task, func(t *testing.T) {
			h := newJournaldBox(t)
			if task == "bootstrap" {
				if err := os.Remove(filepath.Join(h.root, ".deployed-sha")); err != nil {
					t.Fatal(err)
				}
			}
			h.write("repo/logging.mode", "journald\n")
			var stdout, stderr bytes.Buffer
			if code := h.runWithOutput(&stdout, &stderr, "box/"+task+".sh", "next123"); code != 0 ||
				strings.Contains(stdout.String(), "warning") || stderr.String() != volatileJournalWarning ||
				!strings.Contains(h.read("compose-calls"), journalOverride+" up -d ") {
				t.Fatalf("%s must warn once on stderr and start with journald: exit %d, %q", task, code, stderr.String())
			}
		})
	}
}

func TestJournaldDefaultStartParity(t *testing.T) {
	h := newJournaldBox(t)
	h.write("repo/legacy.mk", legacyJournaldMakefile(t))
	// Dotenv content must never participate in mode selection.
	h.write("repo/.env", "OTHER='line one\nGKG_LOG_DRIVER: journald\nline three'\nGKG_LOG_DRIVER=journald\n")
	for _, mode := range []string{"", "json-file", "json-file\n"} {
		if mode != "" {
			h.write("repo/logging.mode", mode)
		}
		for _, target := range []string{"up", "up-cached", "build"} {
			for _, flags := range [][]string{nil, {"LIGHT=1", "PROJECT=fixture", "COMPOSE_EXTRA=deploy/test-extra.yml"}} {
				args := append([]string{"-n", target}, flags...)
				old := runBoxMake(t, h, append([]string{"-f", "legacy.mk"}, args...)...)
				got := runBoxMake(t, h, args...)
				if got != old || strings.Contains(got, journalOverride) {
					t.Errorf("%s default dry-run differs from the pinned legacy recipe", target)
				}
			}
		}
	}
}

func TestAWSBoxDefaultEnvFileParity(t *testing.T) {
	for _, task := range []string{"bootstrap", "deploy"} {
		for _, mode := range []string{"absent", "json-file"} {
			t.Run(task+"/"+mode, func(t *testing.T) {
				h := newJournaldBox(t)
				alternate := filepath.Join(h.dir, "alternate.env")
				h.env = append(h.env, "GKG_ENV_FILE="+alternate)
				h.write("repo/.env", "MEMGRAPH_PASSWORD=fixture\n")
				if task == "bootstrap" {
					if err := os.Remove(filepath.Join(h.root, ".deployed-sha")); err != nil {
						t.Fatal(err)
					}
				}
				if mode == "json-file" {
					h.write("repo/logging.mode", mode+"\n")
				}
				var stdout, stderr bytes.Buffer
				if code := h.runWithOutput(&stdout, &stderr, "box/"+task+".sh", "next123"); code != 0 || stderr.Len() != 0 {
					t.Errorf("%s exit %d, stderr %q", task, code, stderr.String())
				}

				// origin/main uses the Makefile default for build and startup.
				const base = "compose --env-file .env -f deploy/docker-compose.yml"
				want := base + " up -d --build --wait --remove-orphans\n"
				if task == "deploy" {
					want = base + " build\n" + want
				}
				if got := h.read("compose-calls"); got != want {
					t.Errorf("Make Compose arguments = %q, want origin/main %q", got, want)
				}
				if task == "deploy" {
					// The wrapper's own Compose calls use GKG_ENV_FILE.
					if h.count("--env-file "+alternate+" -f deploy/docker-compose.yml run --rm -T --no-deps gkg preflight") != 1 ||
						h.count("--env-file "+alternate+" -f deploy/docker-compose.yml exec -T gkg printenv GKG_API_KEY") != 1 {
						t.Error("deploy preflight and bearer lookup must use the origin/main env-file arguments")
					}
				}
			})
		}
	}
}

func TestAWSBoxEnvLeavesOperatorLoggingMode(t *testing.T) {
	h := newJournaldBox(t)
	const oldKeys = "GKG_LOG_DRIVER=json-file\nGKG_JOURNAL_MAX_USE=2G\nGKG_JOURNAL_RATE_BURST=20000\n"
	h.write("secrets.env", oldKeys)
	h.write("source.env", oldKeys)
	h.write("repo/logging.mode", "journald\n")
	runBoxMake(t, h, "box-env", "ENV_FILE="+filepath.Join(h.dir, "source.env"))
	if out := h.read("secrets.env"); strings.Contains(out, "GKG_LOG_DRIVER=") || strings.Contains(out, "GKG_JOURNAL_") {
		t.Fatal("box env must drop the obsolete logging keys")
	}
	if h.read("repo/logging.mode") != "journald\n" {
		t.Fatal("box env must preserve the operator's mode file")
	}
}

func TestJournaldModeFileParsing(t *testing.T) {
	h := newJournaldBox(t)
	h.write("repo/.env", "MEMGRAPH_PASSWORD=fixture\n")
	h.write("journal-config/50-gkg.conf", "[Journal]\nStorage=persistent\n")
	const modePath = "repo/operator's logging.mode"
	modeArg := "LOGGING_MODE_FILE=" + filepath.Join(h.dir, modePath)
	for _, file := range []string{modePath, "repo/absent/nested/logging.mode"} {
		if out := runBoxMake(t, h, "-n", "ps", "LOGGING_MODE_FILE="+filepath.Join(h.dir, file)); strings.Contains(out, journalOverride) {
			t.Fatal("an absent mode file must select json-file")
		}
	}
	for _, content := range []string{"json-file", "json-file\n"} {
		h.write(modePath, content)
		if out := runBoxMake(t, h, "-n", "ps", modeArg); strings.Contains(out, journalOverride) {
			t.Fatal("a single json-file token must select the default driver")
		}
	}
	for _, content := range []string{"journald", "journald\n"} {
		h.write(modePath, content)
		if out := runBoxMake(t, h, "-n", "ps", modeArg); !strings.Contains(out, journalOverride+" ps") {
			t.Fatal("a single journald token must select the override")
		}
	}
	for _, tc := range []struct{ name, content string }{
		{"empty", ""},
		{"unknown", "systemd\n"},
		{"leading-space", " journald\n"},
		{"trailing-space", "journald \n"},
		{"quoted", "'journald'\n"},
		{"comment", "journald # comment\n"},
		{"two-modes", "journald\njson-file\n"},
		{"extra-newline", "journald\n\n"},
		{"crlf", "journald\r\n"},
		{"nul", "jour\x00nald\n"},
		{"substitution", "$(forbidden-mode-file-command)\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h.write(modePath, tc.content)
			out, err := boxMake(h, "build", modeArg).CombinedOutput()
			if err == nil || !bytes.Contains(out, []byte("logging.mode")) || h.read("compose-calls") != "" {
				t.Fatal("invalid mode file must stop Make before invoking Compose")
			}
			if tc.content != "" && bytes.Contains(out, []byte(tc.content)) {
				t.Fatal("invalid mode contents reached the diagnostic")
			}
		})
	}
	if err := os.Mkdir(filepath.Join(h.root, "logging.mode"), 0700); err != nil {
		t.Fatal(err)
	}
	out, err := boxMake(h, "build").CombinedOutput()
	if err == nil || !bytes.Contains(out, []byte("logging.mode")) || h.read("compose-calls") != "" {
		t.Fatal("non-regular mode file must stop Make before invoking Compose")
	}
}

func TestJournaldModeFileInaccessible(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("permission checks require an unprivileged user")
	}
	for _, tc := range []struct {
		name, file, restricted string
		perm                   os.FileMode
	}{
		{"unreadable-file", "logging.mode", "logging.mode", 0},
		{"unsearchable-parent", "private/logging.mode", "private", 0600},
		{"unsearchable-ancestor", "private/nested/logging.mode", "private", 0600},
		{"missing-under-unsearchable-parent", "private/missing/logging.mode", "private", 0600},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newJournaldBox(t)
			path := filepath.Join(h.root, tc.file)
			if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
				t.Fatal(err)
			}
			if tc.name == "missing-under-unsearchable-parent" {
				if err := os.Remove(filepath.Dir(path)); err != nil {
					t.Fatal(err)
				}
			} else if err := os.WriteFile(path, []byte("journald\n"), 0600); err != nil {
				t.Fatal(err)
			}
			restricted := filepath.Join(h.root, tc.restricted)
			t.Cleanup(func() { _ = os.Chmod(restricted, 0700) })
			if err := os.Chmod(restricted, tc.perm); err != nil {
				t.Fatal(err)
			}
			out, err := boxMake(h, "build", "LOGGING_MODE_FILE="+path).CombinedOutput()
			if err == nil || !bytes.Contains(out, []byte("logging.mode")) || h.read("compose-calls") != "" ||
				bytes.Contains(out, []byte(path)) {
				t.Fatal("inaccessible mode file must stop Make before Compose with a sanitized diagnostic")
			}
		})
	}
}

func TestJournaldSelectorErrorsStopMake(t *testing.T) {
	h := newJournaldBox(t)
	h.write("repo/.env", "MEMGRAPH_PASSWORD=fixture\n")
	h.write("repo/deploy/edge/htpasswd", "fixture:synthetic\n")
	h.write("repo/deploy/aws/box/logging-mode.sh", "exit 74\n")
	for _, target := range []string{"up", "up-cached"} {
		out, err := boxMake(h, target).CombinedOutput()
		if err == nil || !bytes.Contains(out, []byte("logging mode")) || h.read("compose-calls") != "" {
			t.Errorf("%s must fail with a diagnostic before invoking Compose", target)
		}
	}
}

func TestJournaldSetupRejectsDirectoryDestination(t *testing.T) {
	h := newJournaldBox(t)
	h.write("repo/logging.mode", "journald\n")
	conf := filepath.Join(h.dir, "journal-config", "50-gkg.conf")
	if err := os.Mkdir(conf, 0700); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	if code := h.runWithOutput(&stdout, &stderr, "box/journald.sh", "2G", "20000"); code == 0 ||
		stdout.Len() != 0 || stderr.String() != "gkg-box: journal drop-in destination must be a regular file\n" ||
		h.count("systemctl restart") != 0 {
		t.Fatal("a directory destination must fail before restart with a sanitized error")
	}
	if entries, err := os.ReadDir(conf); err != nil || len(entries) != 0 {
		t.Fatal("setup must leave the destination directory untouched")
	}
}

const journalSetupError = "gkg-box: journal setup failed\n"

func TestJournaldSetupFailureAndRetryAppliesDropIn(t *testing.T) {
	for _, failure := range []string{"journal-restart-fail", "journal-flush-fail"} {
		t.Run(failure, func(t *testing.T) {
			h := newJournaldBox(t)
			h.write("repo/logging.mode", "journald\n")
			h.mode(failure)
			var stdout, stderr bytes.Buffer
			if code := h.runWithOutput(&stdout, &stderr, "box/journald.sh", "2G", "20000"); code != 1 ||
				stderr.String() != journalSetupError || stdout.Len() != 0 {
				t.Errorf("incomplete setup must fail with a sanitized diagnostic: exit %d, %q", code, stderr.String())
			}
			dropIn := filepath.Join(h.dir, "journal-config", "50-gkg.conf")
			if _, err := os.Stat(dropIn); !os.IsNotExist(err) {
				t.Fatal("incomplete setup must leave no drop-in so future starts warn")
			}
			h.write("repo/.env", "MEMGRAPH_PASSWORD=fixture\n")
			h.write("repo/deploy/edge/htpasswd", "fixture:synthetic\n")
			cmd := boxMake(h, "up-cached")
			stderr.Reset()
			cmd.Stderr = &stderr
			if err := cmd.Run(); err != nil || stderr.String() != volatileJournalWarning {
				t.Fatal("cached start must warn once and continue after setup failed")
			}
			beforeRetry := h.count("systemctl restart systemd-journald.service")
			h.ok("box/journald.sh", "2G", "20000")
			if h.count("systemctl restart systemd-journald.service") != beforeRetry+1 || h.read("journal-config/50-gkg.conf") == "" {
				t.Fatal("retry must install and apply the drop-in")
			}
		})
	}
}

func TestJournaldSetupFailurePreservesWorkingDropIn(t *testing.T) {
	for _, tc := range []struct{ name, failure, limit string }{
		{"identical-rerun-flush-failure", "journal-flush-fail", "2G"},
		{"changed-limits-restart-failure", "journal-restart-fail", "3G"},
		{"changed-limits-flush-failure", "journal-flush-fail", "3G"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newJournaldBox(t)
			h.write("repo/logging.mode", "journald\n")
			h.ok("box/journald.sh", "2G", "20000")
			const dropIn = "journal-config/50-gkg.conf"
			const restart = "systemctl restart systemd-journald.service"
			previous := h.read(dropIn)
			path := filepath.Join(h.dir, dropIn)
			before, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			h.mode(tc.failure)
			var stdout, stderr bytes.Buffer
			if code := h.runWithOutput(&stdout, &stderr, "box/journald.sh", tc.limit, "20000"); code != 1 ||
				stdout.Len() != 0 || stderr.String() != journalSetupError {
				t.Errorf("failed rerun must exit 1 with a sanitized diagnostic: exit %d, stderr %q", code, stderr.String())
			}
			if got := h.read(dropIn); got != previous {
				t.Fatal("failed rerun must preserve the previous drop-in bytes")
			}
			after, err := os.Stat(path)
			if err != nil || after.Mode() != before.Mode() {
				t.Fatal("the previous drop-in mode must be preserved")
			}
			if tc.limit == "2G" && (!os.SameFile(before, after) || h.count(restart) != 2) {
				t.Fatal("an identical rerun must keep the original file and restart journald once more")
			}
			beforeRetry := h.count(restart)
			h.ok("box/journald.sh", tc.limit, "20000")
			if tc.limit != "2G" && (h.count(restart) != beforeRetry+1 || !strings.Contains(h.read(dropIn), "SystemMaxUse=3G\n")) {
				t.Fatal("retry must apply changed settings and restart journald")
			}
		})
	}
}

// A run killed after publishing the drop-in but before restarting journald
// leaves the new file in place; an identical rerun must still apply it.
func TestJournaldSetupIdenticalRerunRestartsJournald(t *testing.T) {
	h := newJournaldBox(t)
	h.write("repo/logging.mode", "journald\n")
	h.ok("box/journald.sh", "2G", "20000")
	const restart = "systemctl restart systemd-journald.service"
	before := h.count(restart)
	previous := h.read("journal-config/50-gkg.conf")
	h.ok("box/journald.sh", "2G", "20000")
	if h.count(restart) != before+1 || h.read("journal-config/50-gkg.conf") != previous {
		t.Fatal("an identical rerun must keep the drop-in and restart journald")
	}
}

func TestJournaldProbeReportsReadFailure(t *testing.T) {
	h := newJournaldBox(t)
	writeJournaldExecutable(t, filepath.Join(h.bin, "journalctl"), `#!/bin/sh
[ "$1" != --flush ] || exit 0
printf '%s\n' '2026-01-02T03:04:05+0000 private journal payload'
printf '%s\n' 'private journal read error' >&2
exit 74
`)
	var stdout, stderr bytes.Buffer
	if code := h.runWithOutput(&stdout, &stderr, "box/journald.sh", "2G", "20000"); code == 0 ||
		stdout.Len() != 0 || stderr.String() != "gkg-box: journal read failed\n" {
		t.Fatal("a failed journal read must report only a sanitized error and exit nonzero")
	}
}

func newJournaldBox(t *testing.T) *awsHarness {
	t.Helper()
	h := newAWS(t)
	h.stubFilesystemCommand("mv")
	makePath, err := exec.LookPath("make")
	if err != nil {
		t.Fatal(err)
	}
	h.env = append(h.env, "REAL_MAKE="+makePath, "GKG_ENV_FILE=", "GKG_JOURNALD_CONF_DIR="+filepath.Join(h.dir, "journal-config"))
	if err := os.Mkdir(filepath.Join(h.dir, "journal-config"), 0700); err != nil {
		t.Fatal(err)
	}
	h.write("repo/.deployed-sha", "prev123\n")
	h.write("repo/deploy/compose.journald.yml", "services: {}\n")
	h.write("repo/scripts/repo-modes.sh", "exit 0\n")
	if err := os.MkdirAll(filepath.Join(h.root, "deploy/edge"), 0700); err != nil {
		t.Fatal(err)
	}
	writeJournaldExecutable(t, filepath.Join(h.bin, "make"), `#!/bin/sh
exec "$REAL_MAKE" DOCKER="$STUB_DIR/bin/compose-fixture" "$@"
`)
	stub, err := os.ReadFile(filepath.Join(h.bin, "systemctl"))
	if err != nil {
		t.Fatal(err)
	}
	writeJournaldExecutable(t, filepath.Join(h.bin, "flock"), string(stub))
	writeJournaldExecutable(t, filepath.Join(h.bin, "compose-fixture"), `#!/bin/sh
printf '%s\n' "$*" >>"$STUB_DIR/compose-calls"
for arg do
  if [ "$arg" = build ] && [ "${REMOVE_DROP_IN_ON_BUILD:-}" = 1 ]; then
    rm "$GKG_JOURNALD_CONF_DIR/50-gkg.conf" || exit 74
  fi
  if [ "$arg" = "${FAIL_COMPOSE_ARG:-}" ] && [ ! -f "$STUB_DIR/compose-failed" ]; then
    : >"$STUB_DIR/compose-failed"
    exit 74
  fi
done
`)
	return h
}

func useLegacyJournaldRevision(t *testing.T, h *awsHarness, sha string) {
	t.Helper()
	h.write("legacy.mk", legacyJournaldMakefile(t))
	h.env = append(h.env, "LEGACY_SHA="+sha)
	writeJournaldExecutable(t, filepath.Join(h.bin, "git"), `#!/bin/sh
case "$1" in
  fetch) exit 0 ;;
  rev-parse) printf '%s\n' "${3%%^*}" ;;
  checkout)
    if [ "$3" = "$LEGACY_SHA" ]; then
      cp "$STUB_DIR/legacy.mk" "$GKG_ROOT/Makefile" &&
        rm -f "$GKG_ROOT/deploy/aws/box/logging-mode.sh" "$GKG_ROOT/deploy/compose.journald.yml"
    fi
    ;;
  *) exit 99 ;;
esac
`)
}

func legacyJournaldMakefile(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(repoRoot(t), "deploy/testdata/legacy-journald/Makefile"))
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

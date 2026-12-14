package deploy_test

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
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
			t.Errorf("retention probe output = %q, want timestamp only", got)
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
			cmd := exec.Command("/bin/bash", "-o", "pipefail", "-c", code)
			cmd.Env = []string{"PATH=" + bin, "JOURNAL_FIXTURE=" + filepath.Join(root, "deploy/testdata/journal-mixed.txt"),
				"since=2026-01-02", "until=2026-01-04", "ask_id=" + tc.ask}
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("recipe failed: %v\n%s", err, out)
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
				t.Errorf("recipe output = %s, want %s", out, tc.want)
			}
		})
	}
}

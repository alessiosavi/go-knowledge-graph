package main

import (
	"bytes"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/alessiosavi/go-knowledge-graph/internal/config"
	"github.com/alessiosavi/go-knowledge-graph/internal/conversation"
	"github.com/alessiosavi/go-knowledge-graph/internal/obs"
)

func TestAgentStateBackupAndRestorePurges(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "agent.db")
	t.Setenv("GKG_AGENT_STATE_PATH", path)
	db, err := conversation.OpenSQLite(ctx, conversation.SQLiteOptions{Path: path})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	makeRecord := func(id, caller, user string) conversation.ResponseRecord {
		t.Helper()
		access := conversation.Access{Principal: conversation.Principal{Source: "edge", Name: caller}, Domain: "catalog"}
		conv := conversation.Conversation{ID: "conv_" + id, Access: access, User: user}
		rec := conversation.ResponseRecord{ID: "ask_" + id, ConversationID: conv.ID, Access: access, User: user}
		if err := db.Create(ctx, conv, rec); err != nil {
			t.Fatal(err)
		}
		return rec
	}
	left := makeRecord("left", "tenant-a", "visitor")
	right := makeRecord("right", "tenant-b", "visitor")
	kept := makeRecord("kept", "tenant-a", "different")

	checkCommand := func(want int, args ...string) {
		t.Helper()
		var out, stderr bytes.Buffer
		if code := run(append([]string{"agent-state"}, args...), &out, &stderr); code != want {
			t.Fatalf("agent-state %v exit %d, want %d (%s)", args, code, want, stderr.String())
		}
	}
	backup := filepath.Join(t.TempDir(), "backup.db")
	existing := filepath.Join(t.TempDir(), "existing.db")
	if err := os.WriteFile(existing, nil, 0600); err != nil {
		t.Fatal(err)
	}
	checkCommand(1, "backup", "--out", existing)
	if info, err := os.Stat(existing); err != nil || info.Size() != 0 {
		t.Fatalf("backup changed existing empty file: %v, %v", info, err)
	}
	checkCommand(0, "backup", "--out", backup)
	checkCommand(1, "backup", "--out", backup)
	checkCommand(2, "purge", "--user", "visitor", "--conversation", left.ConversationID)
	checkCommand(0, "purge", "--conversation", left.ConversationID)
	checkCommand(0, "purge", "--conversation", left.ConversationID)
	if _, err := db.Get(ctx, left.Access, left.ID); !errors.Is(err, conversation.ErrNotFound) {
		t.Fatalf("purged conversation = %v", err)
	}
	if _, err := db.Get(ctx, right.Access, right.ID); err != nil {
		t.Fatalf("unrelated conversation = %v", err)
	}

	t.Setenv("GKG_AGENT_STATE_PATH", backup)
	restored, err := conversation.OpenSQLite(ctx, conversation.SQLiteOptions{Path: backup, ExistingOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer restored.Close()
	if _, err := restored.Get(ctx, left.Access, left.ID); err != nil {
		t.Fatalf("backup did not contain original conversation: %v", err)
	}
	checkCommand(0, "purge", "--user", "visitor")
	for _, gone := range []conversation.ResponseRecord{left, right} {
		if _, err := restored.Get(ctx, gone.Access, gone.ID); !errors.Is(err, conversation.ErrNotFound) {
			t.Fatalf("restored deletion for %s = %v", gone.ID, err)
		}
	}
	if _, err := restored.Get(ctx, kept.Access, kept.ID); err != nil {
		t.Fatalf("different user was purged: %v", err)
	}

	missing := filepath.Join(t.TempDir(), "missing.db")
	t.Setenv("GKG_AGENT_STATE_PATH", missing)
	checkCommand(1, "purge", "--user", "visitor")
	if _, err := os.Stat(missing); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("purge created the missing database: %v", err)
	}
}

func TestStartAgentStatePublishesSQLitePhysicalBytes(t *testing.T) {
	cfg, err := config.Load("")
	if err != nil {
		t.Fatal(err)
	}
	cfg.Agent.State = config.AgentStateSQLite
	cfg.Agent.StatePath = filepath.Join(t.TempDir(), "agent.db")
	metrics := obs.New()
	state, stop, err := startAgentState(t.Context(), cfg.Agent, metrics)
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	store, ok := state.(*conversation.Cache)
	if !ok {
		t.Fatalf("serving store = %T, want replay cache", state)
	}
	db := store.ConversationStore.(*conversation.SQLite)
	want, err := db.PhysicalBytes()
	if err != nil {
		t.Fatal(err)
	}
	gathered, err := metrics.Registry().Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range gathered {
		if m.GetName() == "gkg_agent_state_physical_bytes" {
			if got := m.Metric[0].GetGauge().GetValue(); got != float64(want) || got <= 0 {
				t.Fatalf("physical-size metric = %v, want %d", got, want)
			}
			return
		}
	}
	t.Fatal("SQLite physical-size metric missing")
}

func TestAgentStatePurgeRefusesServingDatabase(t *testing.T) {
	cfg, err := config.Load("")
	if err != nil {
		t.Fatal(err)
	}
	cfg.Agent.State = config.AgentStateSQLite
	cfg.Agent.StatePath = filepath.Join(t.TempDir(), "agent.db")
	t.Setenv("GKG_AGENT_STATE_PATH", cfg.Agent.StatePath)
	state, stop, err := startAgentState(t.Context(), cfg.Agent, obs.New())
	if err != nil {
		t.Fatal(err)
	}
	stopped := false
	defer func() {
		if !stopped {
			stop()
		}
	}()
	access := conversation.Access{Principal: conversation.Principal{Name: "existing-caller"}, Domain: "shop"}
	conv := conversation.Conversation{ID: "existing", Access: access, User: "visitor"}
	first := conversation.ResponseRecord{ID: "first", ConversationID: conv.ID, Access: access, User: conv.User}
	if err := state.Create(t.Context(), conv, first); err != nil {
		t.Fatal(err)
	}
	args := []string{"agent-state", "purge", "--user", conv.User}
	var out, stderr bytes.Buffer
	if _, stopSecond, err := startAgentState(t.Context(), cfg.Agent, obs.New()); !errors.Is(err, errAgentStateLocked) {
		if stopSecond != nil {
			stopSecond()
		}
		t.Fatalf("second server startup = %v, want lock contention", err)
	}
	if code := run(args, &out, &stderr); code != 1 || !strings.Contains(stderr.String(), "stop gkg serve") {
		t.Fatalf("live purge = %d, stdout=%q, stderr=%q", code, &out, &stderr)
	}
	if _, err := state.Get(t.Context(), access, first.ID); err != nil {
		t.Fatalf("rejected purge removed existing rows: %v", err)
	}
	if code := run([]string{"agent-state", "backup", "--out", filepath.Join(t.TempDir(), "backup.db")}, &out, &stderr); code != 0 {
		t.Fatalf("live backup = %d, stderr=%q", code, &stderr)
	}
	stop()
	stopped = true
	if code := run(args, &out, &stderr); code != 0 || !strings.Contains(out.String(), "Purged 1 conversations.") {
		t.Fatalf("offline purge = %d, stdout=%q, stderr=%q", code, &out, &stderr)
	}
}

func TestAgentStatePathAliasesUseServingLockAndDatabase(t *testing.T) {
	dir := t.TempDir()
	nested := filepath.Join(dir, "nested", "sub")
	if err := os.MkdirAll(nested, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(nested, filepath.Join(dir, "alias")); err != nil {
		t.Fatal(err)
	}
	cfg := config.AgentConfig{
		State: config.AgentStateSQLite, StateHotMB: 1,
		StatePath: dir + "/alias/../agent.db",
	}
	state, stop, err := startAgentState(t.Context(), cfg, obs.New())
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	access := conversation.Access{Principal: conversation.Principal{Name: "caller"}, Domain: "shop"}
	conv := conversation.Conversation{ID: "existing", Access: access, User: "visitor"}
	first := conversation.ResponseRecord{ID: "first", ConversationID: conv.ID, Access: access, User: conv.User}
	if err := state.Create(t.Context(), conv, first); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GKG_AGENT_STATE_PATH", filepath.Join(dir, "agent.db"))
	var out, stderr bytes.Buffer
	if code := run([]string{"agent-state", "purge", "--user", conv.User}, &out, &stderr); code != 1 || !strings.Contains(stderr.String(), "stop gkg serve") {
		t.Fatalf("live purge via equivalent path = %d, stdout=%q, stderr=%q", code, &out, &stderr)
	}
	if _, err := state.Get(t.Context(), access, first.ID); err != nil {
		t.Fatalf("rejected purge removed existing rows: %v", err)
	}
	parentLink := filepath.Join(t.TempDir(), "parent")
	if err := os.Symlink(dir, parentLink); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GKG_AGENT_STATE_PATH", filepath.Join(parentLink, "agent.db"))
	dest := filepath.Join(t.TempDir(), "backup.db")
	if code := run([]string{"agent-state", "backup", "--out", dest}, &out, &stderr); code != 0 {
		t.Fatalf("live backup via directory symlink = %d, stderr=%q", code, &stderr)
	}
	restored, err := conversation.OpenSQLite(t.Context(), conversation.SQLiteOptions{Path: dest, ExistingOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer restored.Close()
	if _, err := restored.Get(t.Context(), access, first.ID); err != nil {
		t.Fatalf("backup through alias lost the serving row: %v", err)
	}
}

func TestAgentStateRejectsForeignBackup(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "foreign.db")
	t.Setenv("GKG_AGENT_STATE_PATH", path)
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.ExecContext(t.Context(), "CREATE TABLE other_app (data TEXT); PRAGMA user_version=1"); err != nil {
		t.Fatal(err)
	}
	var out, stderr bytes.Buffer
	dest := filepath.Join(dir, "backup.db")
	if code := run([]string{"agent-state", "backup", "--out", dest}, &out, &stderr); code != 1 || !strings.Contains(stderr.String(), "application ID") {
		t.Errorf("foreign backup = %d, stdout=%q, stderr=%q", code, &out, &stderr)
	}
	if _, err := os.Stat(dest); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("foreign backup published a file: %v", err)
	}
	var mode string
	if err := db.QueryRowContext(t.Context(), "PRAGMA journal_mode").Scan(&mode); err != nil || mode != "delete" {
		t.Fatalf("foreign source journal mode = %q, err=%v", mode, err)
	}
}

package conversation

import (
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestSQLiteReplayBudgetAndCheckpointScope(t *testing.T) {
	ctx := t.Context()
	store := openTestSQLite(t, filepath.Join(t.TempDir(), "state.db"), SQLiteOptions{ReplayMaxBytes: 1024})
	conv, root := sqliteFixture("root")
	root.Turn.Input = strings.Repeat("x", 4096)
	root.Checkpoint = &Checkpoint{Summary: strings.Repeat("x", 4096)}
	root.AuthorizationScope = []string{"ancestor-domain"}
	if err := store.Create(ctx, conv, root); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Replay(ctx, root.Access, root.ID); !errors.Is(err, errSQLiteReplayLimit) {
		t.Fatalf("oversized visible turn = %v", err)
	}
	child := root
	child.ID, child.PreviousID = "child", root.ID
	child.Turn.Input, child.Checkpoint = "current", &Checkpoint{Summary: "current checkpoint"}
	child.AuthorizationScope = []string{"checkpoint-domain"}
	if err := store.Append(ctx, child); err != nil {
		t.Fatal(err)
	}
	tip := child
	tip.ID, tip.PreviousID = "tip", child.ID
	tip.Turn.Input, tip.Checkpoint = "latest", nil
	tip.AuthorizationScope = []string{"tip-domain"}
	if err := store.Append(ctx, tip); err != nil {
		t.Fatal(err)
	}
	got, err := store.Replay(ctx, tip.Access, tip.ID)
	if err != nil {
		t.Fatalf("bounded replay across oversized checkpoint-hidden blobs: %v", err)
	}
	if got.Checkpoint == nil || got.Checkpoint.Summary != "current checkpoint" ||
		len(got.Turns) != 2 || got.Turns[0].Input != "current" || got.Turns[1].Input != "latest" {
		t.Fatalf("wrong checkpoint or turn order: %+v", got)
	}
	if want := []string{"ancestor-domain", "checkpoint-domain", "tip-domain"}; !reflect.DeepEqual(got.AuthorizationScope, want) {
		t.Fatalf("scope = %v, want %v", got.AuthorizationScope, want)
	}
	if _, err := store.writer.ExecContext(ctx, "UPDATE responses SET authorization_scope = zeroblob(2048) WHERE id = ?", root.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Replay(ctx, tip.Access, tip.ID); !errors.Is(err, errSQLiteReplayLimit) {
		t.Fatalf("oversized checkpoint-hidden scope = %v", err)
	}
}

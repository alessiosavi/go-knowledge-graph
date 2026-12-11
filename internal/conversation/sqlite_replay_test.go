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
	if _, err := store.Replay(ctx, root.Access, root.ID); !errors.Is(err, ErrReplayLimit) {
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
	if _, err := store.Replay(ctx, tip.Access, tip.ID); !errors.Is(err, ErrReplayLimit) {
		t.Fatalf("oversized checkpoint-hidden scope = %v", err)
	}
}

func TestSQLiteReplayPagesStayOnLineage(t *testing.T) {
	ctx := t.Context()
	store := NewCache(openTestSQLite(t, filepath.Join(t.TempDir(), "state.db"), SQLiteOptions{ReplayMaxBytes: 1200}), 8, 1200)
	conv, root := sqliteFixture("root")
	root.Turn.Input = strings.Repeat("x", 2000)
	root.AuthorizationScope = []string{"hidden"}
	if err := store.Create(ctx, conv, root); err != nil {
		t.Fatal(err)
	}
	appendTurn := func(id, parent string, checkpoint *Checkpoint) {
		t.Helper()
		rec := root
		rec.ID, rec.PreviousID, rec.Checkpoint = id, parent, checkpoint
		rec.Turn = Turn{Input: id + strings.Repeat("x", 360)}
		rec.AuthorizationScope = []string{id}
		if err := store.Append(ctx, rec); err != nil {
			t.Fatal(err)
		}
	}
	appendTurn("oldest", root.ID, &Checkpoint{Summary: "older history"})
	appendTurn("middle", "oldest", nil)
	appendTurn("tip", "middle", nil)
	if _, err := store.Replay(ctx, root.Access, "tip"); !errors.Is(err, ErrReplayLimit) {
		t.Fatalf("full replay = %v, want read cap error", err)
	}
	var cursor ReplayCursor
	for i, id := range []string{"oldest", "middle", "tip"} {
		page, err := store.ReplayPage(ctx, root.Access, "tip", cursor)
		if err != nil {
			t.Fatal(err)
		}
		if len(page.Turns) != 1 || !strings.HasPrefix(page.Turns[0].Input, id) {
			t.Fatalf("page %d: unexpected turns %+v", i, page.Turns)
		}
		if want := []string{"hidden", "middle", "oldest", "tip"}; !reflect.DeepEqual(page.AuthorizationScope, want) {
			t.Fatalf("page %d scope = %v, want %v", i, page.AuthorizationScope, want)
		}
		if i == 0 {
			if page.Checkpoint == nil || page.Checkpoint.Summary != "older history" {
				t.Fatalf("first page missing checkpoint: %+v", page.Checkpoint)
			}
			appendTurn("sibling", "oldest", nil)
		} else if page.Checkpoint != nil {
			t.Fatalf("page %d repeated the checkpoint", i)
		}
		cursor = page.Next
		if done := cursor == (ReplayCursor{}); done != (id == "tip") {
			t.Fatalf("page %d: wrong end state (%t)", i, done)
		}
	}

	page, err := store.ReplayPage(ctx, root.Access, "tip", ReplayCursor{})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SaveCheckpoint(ctx, conv.ID, "middle", Checkpoint{Summary: "new checkpoint"}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ReplayPage(ctx, root.Access, "tip", page.Next); !errors.Is(err, ErrConflict) {
		t.Fatalf("cursor resumed after its checkpoint boundary changed: %v", err)
	}
}

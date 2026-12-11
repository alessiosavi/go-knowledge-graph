package graph_test

import (
	"context"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/alessiosavi/go-knowledge-graph/internal/config"
	"github.com/alessiosavi/go-knowledge-graph/internal/graph"
	"github.com/alessiosavi/go-knowledge-graph/internal/graph/graphtest"
)

func TestChunkVectorsMemgraphFreshness(t *testing.T) {
	provision := graphtest.Store(t)
	ctx := t.Context()
	if _, err := provision.ChunkVectorMemoryBytes(ctx); err != nil {
		t.Fatalf("read tracked memory: %v", err)
	}
	uri := os.Getenv(graphtest.URIEnv)
	const space, dim = "simulated|fixture|8", 8
	const approved, outside = "chunk-vectors-fixture", "chunk-vectors-outside"
	cfg := config.ChunkVectorConfig{Mode: config.ChunkVectorsOn, Domains: []string{approved}, Capacity: 128}
	open := func(write bool, admission graph.ChunkVectorAdmission) *graph.Store {
		t.Helper()
		st, err := graph.Open(ctx, config.Config{Memgraph: config.MemgraphConfig{URI: uri}})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = st.Close(context.Background()) })
		if err := st.PrepareChunkVectors(ctx, cfg, space, dim, write, false, admission, nil); err != nil {
			t.Fatal(err)
		}
		return st
	}
	admit := func(context.Context, int) error { return nil }
	st := open(true, admit)
	t.Cleanup(func() {
		rawRun(t, uri, `MATCH (m:GkgMeta {id:'chunk_vectors'}) DELETE m`)
		rawRun(t, uri, "DROP VECTOR INDEX chunk_vec")
	})

	rawRun(t, uri, `CREATE (:Domain {id:'chunk-vectors-fixture'}), (:Domain {id:'chunk-vectors-outside'})`)
	t.Cleanup(func() {
		rawRun(t, uri, `MATCH (r:DomainDecision {op_id:'chunk-vectors-move'}) DELETE r`)
		rawRun(t, uri, `MATCH (d:Domain) WHERE d.id IN ['chunk-vectors-fixture','chunk-vectors-outside'] DETACH DELETE d`)
	})
	date, err := graph.ParseDocumentDate("2025-01-01", time.Now)
	if err != nil {
		t.Fatal(err)
	}
	input := graph.DocumentInput{DocumentDate: date, Kind: "text", Source: fmt.Sprintf("chunk-vector-%d", time.Now().UnixNano()), Hash: "hash", Domain: cfg.Domains[0]}
	doc, err := st.UpsertDocument(ctx, input)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := provision.DeleteDocument(context.Background(), doc.ID); err != nil {
			t.Error(err)
		}
	})
	put := func(text string) {
		t.Helper()
		if err := st.PutChunks(ctx, doc.ID, []graph.Chunk{{Text: text}}); err != nil {
			t.Fatal(err)
		}
	}
	put("First input")
	generation := graph.ChunkVectorGeneration(space)
	claim := func() graph.ChunkVectorInput {
		t.Helper()
		rows, err := st.PendingChunkVectors(ctx, generation, "", 2)
		if err != nil || len(rows) != 1 {
			t.Fatalf("pending = %+v, %v", rows, err)
		}
		return rows[0]
	}
	vector := graphtest.Vector(doc.ID, dim)
	commit := func(c graph.ChunkVectorInput, want int) {
		t.Helper()
		count, err := st.CommitChunkVectors(ctx, generation, []graph.ChunkVectorResult{{ChunkVectorInput: c, Vector: vector}})
		if err != nil || count != want {
			t.Fatalf("committed %d, want %d, error = %v", count, want, err)
		}
	}
	t.Run("TitleCommitInterleaving", func(t *testing.T) {
		old := claim()
		snapshot := make(chan struct{})
		resume := make(chan struct{})
		var first sync.Once
		armCommit := false
		committer := open(true, func(callCtx context.Context, _ int) error {
			if armCommit {
				first.Do(func() { close(snapshot) })
				select {
				case <-resume:
				case <-callCtx.Done():
					return callCtx.Err()
				}
			}
			return nil
		})
		armCommit = true
		type commitResult struct {
			count int
			err   error
		}
		raceCtx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		defer cancel()
		done := make(chan commitResult, 1)
		go func() {
			count, err := committer.CommitChunkVectors(raceCtx, generation, []graph.ChunkVectorResult{{ChunkVectorInput: old, Vector: vector}})
			done <- commitResult{count, err}
		}()
		select {
		case <-snapshot:
		case result := <-done:
			t.Fatalf("commit never reached admission: %+v", result)
		case <-raceCtx.Done():
			t.Fatal(raceCtx.Err())
		}
		_, err := st.SetMissingDocumentTitles(raceCtx, approved, []graph.DocumentTitleUpdate{
			{ID: doc.ID, Title: "Interleaved title", TitleSource: "fixture"},
		})
		close(resume)
		if err != nil {
			t.Fatal(err)
		}
		select {
		case result := <-done:
			if result.count != 0 || result.err != nil && !graph.IsTransientWriteError(result.err) {
				t.Fatalf("old title committed after concurrent repair: %+v", result)
			}
		case <-raceCtx.Done():
			t.Fatal(raceCtx.Err())
		}
		if current := claim(); current.Fingerprint == old.Fingerprint {
			t.Fatalf("title repair did not replace pending fingerprint: %+v", current)
		}
	})
	// Restore an empty title for the separate repair-after-commit journey.
	input.Force = true
	if _, err := st.UpsertDocument(ctx, input); err != nil {
		t.Fatal(err)
	}
	commit(claim(), 1)
	assertPhase := func(reader *graph.Store, want graph.ChunkVectorPhase) {
		t.Helper()
		state, err := reader.ChunkVectorState(ctx)
		if err != nil || state.Phase != want {
			t.Fatalf("reopened phase = %s, want %s, error = %v", state.Phase, want, err)
		}
	}
	assertPhase(open(false, admit), graph.ChunkVectorBackfilling)
	for _, transition := range [][2]graph.ChunkVectorPhase{
		{graph.ChunkVectorBackfilling, graph.ChunkVectorValidating},
		{graph.ChunkVectorValidating, graph.ChunkVectorReady},
	} {
		if err := st.AdvanceChunkVectorPhase(ctx, generation, transition[0], transition[1]); err != nil {
			t.Fatal(err)
		}
		assertPhase(open(false, admit), transition[1])
	}
	checkHits := func(reader *graph.Store, want int) {
		t.Helper()
		hits, err := reader.ChunkDenseRound(ctx, vector, 10, graph.Exact(cfg.Domains[0]), graph.DateWindow{}, space)
		if err != nil || len(hits) != want {
			t.Fatalf("dense hits = %+v, want %d, error = %v", hits, want, err)
		}
	}
	restartAdmissions := 0
	cfg.Mode = config.ChunkVectorsPaused
	paused := open(false, func(context.Context, int) error { restartAdmissions++; return nil })
	if restartAdmissions != 1 {
		t.Fatalf("restart admission checks = %d", restartAdmissions)
	}
	checkHits(paused, 1)
	window, err := graph.ParseDateWindow("2026-01-01", "")
	if err != nil {
		t.Fatal(err)
	}
	childScope := graph.Scope{Root: "parent", Domains: []string{"parent", approved}}
	for _, tc := range []struct {
		scope  graph.Scope
		window graph.DateWindow
		want   bool
	}{
		{scope: childScope, want: true},
		{scope: childScope, window: window},
		{scope: graph.Exact(outside)},
	} {
		ok, err := paused.ChunkDenseEligible(ctx, nil, space, tc.scope, tc.window)
		if err != nil || ok != tc.want {
			t.Fatalf("eligible scope=%+v window=%+v: %v, %v", tc.scope, tc.window, ok, err)
		}
		hits, err := paused.ChunkDenseRound(ctx, vector, 10, tc.scope, tc.window, space)
		if err != nil || (len(hits) > 0) != tc.want {
			t.Fatalf("dense hits scope=%+v window=%+v: %+v, %v", tc.scope, tc.window, hits, err)
		}
	}
	cfg.Mode = config.ChunkVectorsOff
	off := open(false, nil)
	if err := off.PrepareChunkVectors(ctx, cfg, "simulated|other-model|8", dim, false, false, nil, nil); err != nil {
		t.Fatalf("off startup fenced by existing vector space: %v", err)
	}
	if err := off.PutChunks(ctx, doc.ID, []graph.Chunk{{Text: "Rewritten input"}}); err != nil {
		t.Fatal(err)
	}
	cfg.Mode = config.ChunkVectorsPaused
	checkHits(paused, 0)
	stale := claim()
	put("Another rewrite")
	commit(stale, 0)
	commit(claim(), 1)
	if _, err := st.SetMissingDocumentTitles(ctx, cfg.Domains[0], []graph.DocumentTitleUpdate{
		{ID: doc.ID, Title: "Title repair", TitleSource: "fixture"},
	}); err != nil {
		t.Fatal(err)
	}
	checkHits(paused, 0)
	commit(claim(), 1)

	input.Title, input.Force = "Forced update", true
	if _, err := st.UpsertDocument(ctx, input); err != nil {
		t.Fatal(err)
	}
	checkHits(paused, 0)
	commit(claim(), 1)
	if err := st.DeleteChunksFrom(ctx, doc.ID, 0); err != nil {
		t.Fatal(err)
	}
	checkHits(paused, 0)
	if err := st.PutChunks(ctx, doc.ID, []graph.Chunk{
		{Seq: 0, Text: "Eligible indexed passage"},
		{Seq: 1, Text: "Still in an approved domain at selection"},
	}); err != nil {
		t.Fatal(err)
	}
	pending, err := st.PendingChunkVectors(ctx, generation, "", 3)
	if err != nil || len(pending) != 2 {
		t.Fatalf("pending = %+v, %v", pending, err)
	}
	commit(pending[0], 1)
	moved := pending[1]
	checkHits(paused, 1)
	for _, phase := range []graph.ChunkVectorPhase{graph.ChunkVectorClearing, graph.ChunkVectorValidating} {
		rawRun(t, uri, fmt.Sprintf(`MATCH (m:GkgMeta {id:'chunk_vectors'}) SET m.phase='%s'`, phase))
		assertPhase(open(false, admit), phase)
		checkHits(paused, 0)
		commit(moved, 0)
	}
	rawRun(t, uri, `MATCH (m:GkgMeta {id:'chunk_vectors'}) SET m.phase='ready'`)
	checkHits(paused, 1)
	if err := st.SetStatus(ctx, doc.ID, graph.StatusDone, ""); err != nil {
		t.Fatal(err)
	}
	// The MCP and eval reader path can consume ready vectors but cannot
	// select, publish, clear or provision worker state.
	cfg.Mode = config.ChunkVectorsOn
	reader := open(false, admit)
	checkHits(reader, 1)
	if pending, err := reader.PendingChunkVectors(ctx, generation, "", 3); err != nil || len(pending) != 0 {
		t.Fatalf("read-only process can claim work: %v, %v", pending, err)
	}
	if n, err := reader.CommitChunkVectors(ctx, generation, []graph.ChunkVectorResult{{ChunkVectorInput: moved, Vector: vector}}); err != nil || n != 0 {
		t.Fatalf("read-only process can publish work: %d, %v", n, err)
	}

	t.Run("MoveDuringRequest", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		sending, finish := make(chan struct{}), make(chan struct{})
		defer close(finish)
		done := make(chan error, 1)
		go func() {
			items, err := st.ApprovedChunkVectorInputs(ctx, generation, []graph.ChunkVectorInput{moved})
			if err != nil || len(items) != 1 {
				done <- fmt.Errorf("approved inputs = %+v, %v", items, err)
				return
			}
			close(sending)
			select {
			case <-finish:
				done <- nil
			case <-ctx.Done():
				done <- ctx.Err()
			}
		}()
		select {
		case <-sending:
		case err := <-done:
			t.Fatal(err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		if err := st.MoveDocument(ctx, doc.ID, outside, "chunk-vectors-move", "move", "fixture"); err != nil {
			t.Fatal(err)
		}
		unrelated, err := st.UpsertDocument(ctx, graph.DocumentInput{Kind: "text", Source: input.Source + "-unrelated", Hash: "hash"})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := st.DeleteDocument(context.Background(), unrelated.ID); err != nil {
				t.Error(err)
			}
		})
	})
	if items, err := st.ApprovedChunkVectorInputs(ctx, generation, []graph.ChunkVectorInput{moved}); err != nil || len(items) != 0 {
		t.Fatalf("a completed move left the dispatch approved: %v, %v", items, err)
	}
	commit(moved, 0)
	checkHits(paused, 0)

	if err := st.CheckChunkVectorSpace(ctx, "simulated|other-model|8"); err == nil {
		t.Fatal("same-dimension model switch was accepted")
	}
}

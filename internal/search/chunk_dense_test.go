package search_test

import (
	"context"
	"errors"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alessiosavi/go-knowledge-graph/internal/graph"
	"github.com/alessiosavi/go-knowledge-graph/internal/search"
)

type denseSearchStore struct {
	vectorErrorStore
	rounds    []int
	failAfter int
	ready     bool
}

func (s *denseSearchStore) ChunkDenseEligible(_ context.Context, override *bool, _ string, scope graph.Scope, _ graph.DateWindow) (bool, error) {
	return s.ready && override != nil && *override && scope.Root != "outside", nil
}

func (s *denseSearchStore) ChunkTextSearchInWindow(context.Context, string, graph.Scope, int, graph.DateWindow) ([]graph.ChunkSearchRow, error) {
	return []graph.ChunkSearchRow{{ID: "lexical", Text: "Lexical hit"}}, nil
}

func (s *denseSearchStore) ChunkDenseRound(_ context.Context, _ []float64, depth int, scope graph.Scope, window graph.DateWindow, _ string) ([]graph.ChunkDenseHit, error) {
	s.rounds = append(s.rounds, depth)
	if s.failAfter != 0 && len(s.rounds) > s.failAfter {
		return nil, graph.ErrQueryTimeout
	}
	first := graph.ChunkDenseHit{ChunkSearchRow: graph.ChunkSearchRow{ID: "semantic", Domain: scope.Root, Text: "Semantic hit"}, Distance: 0.1}
	if depth >= 20 && window != (graph.DateWindow{}) {
		return []graph.ChunkDenseHit{first, {ChunkSearchRow: graph.ChunkSearchRow{ID: "dated-child", Domain: "child"}, Distance: 0.2}}, nil
	}
	return []graph.ChunkDenseHit{first}, nil
}

func (s *denseSearchStore) EntityVectorSearch(context.Context, []float64, int) ([]string, error) {
	return []string{"text-hit"}, nil
}

type denseQueryEmbedder struct{ calls atomic.Int32 }

func (*denseQueryEmbedder) Space() string { return "test-space" }

func (e *denseQueryEmbedder) EmbedQuery(ctx context.Context, _ string) ([]float64, error) {
	e.calls.Add(1)
	if _, ok := ctx.Deadline(); !ok {
		return nil, errors.New("missing provider deadline")
	}
	return []float64{1}, nil
}

func TestChunkDenseAvoidsIneligibleEmbedding(t *testing.T) {
	st := &denseSearchStore{ready: true}
	e := &denseQueryEmbedder{}
	override := search.WithEvalLegOverrides(map[string]bool{"chunk_dense": true})
	for _, tc := range []struct {
		query, kind string
		opt         []search.Option
	}{
		{query: "words", kind: "chunk"},
		{query: "words", kind: "chunk", opt: []search.Option{override, search.InScope(graph.Exact("outside"))}},
		{query: "!", kind: "auto", opt: []search.Option{override}},
		{query: "words", kind: "unknown", opt: []search.Option{override}},
		{query: " ", kind: "auto", opt: []search.Option{override}},
	} {
		_, _ = search.Query(t.Context(), st, e, tc.query, tc.kind, 2, tc.opt...)
	}
	if e.calls.Load() != 0 || len(st.rounds) != 0 {
		t.Fatalf("provider calls = %d, ANN rounds = %v", e.calls.Load(), st.rounds)
	}
}

func TestChunkDenseSharedFutureAndEvidenceSlot(t *testing.T) {
	st := &denseSearchStore{ready: true, failAfter: 1}
	e := &denseQueryEmbedder{}
	hits, err := search.Query(t.Context(), st, e, "test entity", "auto", 2,
		search.WithEvalLegOverrides(map[string]bool{"chunk_dense": true, "chunk_same_text": false}),
		search.ReservePassage(nil))
	if err != nil || len(hits) != 2 || hits[0].ID != "text-hit" || hits[1].Kind != "chunk" {
		t.Fatalf("hits = %+v, error = %v", hits, err)
	}
	if e.calls.Load() != 1 || !slices.Equal(st.rounds, []int{10, 20}) {
		t.Fatalf("provider calls = %d, ANN rounds = %v", e.calls.Load(), st.rounds)
	}
}

func TestChunkDenseKeepsHitsWhenLaterRoundTimesOut(t *testing.T) {
	st := &denseSearchStore{ready: true, failAfter: 1}
	hits, err := search.Query(t.Context(), st, &denseQueryEmbedder{}, "paraphrase", "chunk", 2,
		search.WithEvalLegOverrides(map[string]bool{"chunk_dense": true, "chunk_same_text": false}))
	if err != nil || len(hits) != 2 || hits[1].ID != "semantic" || !slices.Equal(st.rounds, []int{10, 20}) {
		t.Fatalf("hits = %+v, rounds = %v, error = %v", hits, st.rounds, err)
	}
}

func TestChunkDenseOverfetchesForWindowAndScope(t *testing.T) {
	st := &denseSearchStore{ready: true}
	w, err := graph.ParseDateWindow("2026-01-01", "2026-01-02")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	hits, err := search.Query(ctx, st, &denseQueryEmbedder{}, "paraphrase", "chunk", 3,
		search.InScope(graph.Scope{Root: "parent", Domains: []string{"parent", "child"}}), search.InDateWindow(w),
		search.WithEvalLegOverrides(map[string]bool{"chunk_dense": true, "chunk_same_text": false}))
	if err != nil || len(hits) != 3 || hits[2].ID != "dated-child" || !slices.Equal(st.rounds[:2], []int{15, 30}) {
		t.Fatalf("hits = %+v, rounds = %v, error = %v", hits, st.rounds, err)
	}
}

type noEligibleVectorStore struct{ denseSearchStore }

func (*noEligibleVectorStore) EntityVectorEligible(context.Context, string) (bool, error) {
	return false, nil
}

func TestAutoSearchSkipsProviderWithNoEligibleVectorIndex(t *testing.T) {
	st := &noEligibleVectorStore{}
	e := &denseQueryEmbedder{}
	hits, err := search.Query(t.Context(), st, e, "test entity", "auto", 2)
	if err != nil || len(hits) != 2 || e.calls.Load() != 0 {
		t.Fatalf("lexical hits = %+v, calls = %d, error = %v", hits, e.calls.Load(), err)
	}
}

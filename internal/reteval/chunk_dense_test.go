package reteval

import (
	"context"
	"slices"
	"testing"

	"github.com/alessiosavi/go-knowledge-graph/internal/graph"
	"github.com/alessiosavi/go-knowledge-graph/internal/search"
)

type denseGateStore struct{ gateStore }
type denseGateEmbedder struct{ gateEmbedder }

func (denseGateEmbedder) Space() string { return "fixture" }

func (*denseGateStore) ChunkDenseEligible(_ context.Context, override *bool, space string, scope graph.Scope, _ graph.DateWindow) (bool, error) {
	return override != nil && *override && space == "fixture" && scope.Contains("child"), nil
}

func (*denseGateStore) ChunkDenseRound(context.Context, []float64, int, graph.Scope, graph.DateWindow, string) ([]graph.ChunkDenseHit, error) {
	return []graph.ChunkDenseHit{{ChunkSearchRow: graph.ChunkSearchRow{ID: "dense-gold", Domain: "child", Text: "Dense evidence."}}}, nil
}

func TestEvalSearchAtAppliesChunkDenseOverride(t *testing.T) {
	st := &denseGateStore{}
	deps := Deps{Store: st, Embedder: denseGateEmbedder{}}
	scope, err := st.ResolveScope(t.Context(), "parent")
	if err != nil {
		t.Fatal(err)
	}
	for _, enabled := range []bool{false, true} {
		override := search.WithEvalLegOverrides(map[string]bool{"chunk_dense": enabled})
		hits, legs, err := searchAt(t.Context(), deps, "fixture query", "chunk", 2, scope, graph.DateWindow{}, override)
		_, ran := legs["chunk_dense"]
		if err != nil || ran != enabled || slices.ContainsFunc(hits, func(hit search.Hit) bool { return hit.ID == "dense-gold" }) != enabled {
			t.Fatalf("override=%t, hits=%v, legs=%v, error=%v", enabled, hits, legs, err)
		}
	}
}

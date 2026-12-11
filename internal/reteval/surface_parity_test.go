package reteval

import (
	"context"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/alessiosavi/go-knowledge-graph/internal/graph"
	"github.com/alessiosavi/go-knowledge-graph/internal/search"
)

func TestDenseEvalUsesSurfaceRanking(t *testing.T) {
	st := &denseGateStore{}
	emb := denseGateEmbedder{}
	ctx := t.Context()
	scope, err := st.ResolveScope(ctx, "parent")
	if err != nil {
		t.Fatal(err)
	}
	opt := search.WithEvalLegOverrides(map[string]bool{"chunk_dense": true})
	ids := func(hits []search.Hit) []string {
		out := make([]string, len(hits))
		for i, hit := range hits {
			out[i] = hit.ID
		}
		return out
	}
	for _, k := range []int{1, 2, 3} {
		surface, err := search.Query(ctx, st, emb, "fixture query", "auto", k, search.InScope(scope), opt)
		if err != nil {
			t.Fatal(err)
		}
		eval, legs, err := searchAt(ctx, Deps{Store: st, Embedder: emb}, "fixture query", "auto", k, scope, graph.DateWindow{}, opt)
		if err != nil {
			t.Fatal(err)
		}
		if legs["chunk_dense"] != 1 || !slices.Equal(ids(eval), ids(surface)) {
			t.Fatalf("k=%d: eval = %v, surface = %v, legs = %v", k, ids(eval), ids(surface), legs)
		}
	}
}

type slowQueryEmbedder struct{}

func (slowQueryEmbedder) EmbedQuery(ctx context.Context, _ string) ([]float64, error) {
	timer := time.NewTimer(600 * time.Millisecond)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-timer.C:
		return []float64{1}, nil
	}
}

func TestChunkOffPreservesEntityVectorUnderReadBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
		defer cancel()
		st := &gateStore{}
		_, _, err := searchAt(ctx, Deps{Store: st, Embedder: slowQueryEmbedder{}}, "fixture query",
			"entity", 2, graph.Exact("parent"), graph.DateWindow{}, search.WithEvalLegOverrides(map[string]bool{"chunk_dense": false}))
		if err != nil {
			t.Fatal(err)
		}
		if len(st.vectorLimits) != 1 {
			t.Fatalf("600 ms embedder within 4 s read budget produced %d entity ANN reads", len(st.vectorLimits))
		}
	})
}

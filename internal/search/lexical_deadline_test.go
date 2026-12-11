package search_test

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/alessiosavi/go-knowledge-graph/internal/graph"
	"github.com/alessiosavi/go-knowledge-graph/internal/search"
)

type stalledEligibilityStore struct{ denseSearchStore }

func (*stalledEligibilityStore) EntityVectorEligible(ctx context.Context, _ string) (bool, error) {
	<-ctx.Done()
	return false, ctx.Err()
}
func (*stalledEligibilityStore) EntityTextSearchIn(ctx context.Context, _ string, _ graph.Scope, _ int) ([]graph.EntitySearchRow, error) {
	select {
	case <-time.After(75 * time.Millisecond):
		return []graph.EntitySearchRow{{ID: "lexical", Name: "Expected entity"}}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func TestReviewOffSearchLexicalSurvivesVectorProbeTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		st := &stalledEligibilityStore{}
		ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		defer cancel()
		hits, err := search.Query(ctx, st, nil, "fixture", "entity", 1)
		if err != nil || len(hits) != 1 {
			t.Fatalf("lexical control: hits=%v err=%v", hits, err)
		}
	})
	synctest.Test(t, func(t *testing.T) {
		st := &stalledEligibilityStore{}
		ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		defer cancel()
		emb := &denseQueryEmbedder{}
		hits, err := search.Query(ctx, st, emb, "fixture", "entity", 1)
		if err != nil || len(hits) != 1 {
			t.Fatalf("dense off, optional entity probe timed out: hits=%v err=%v provider_calls=%d", hits, err, emb.calls.Load())
		}
	})
}

func (*stalledEligibilityStore) ChunkDenseEligible(ctx context.Context, _ *bool, _ string, _ graph.Scope, _ graph.DateWindow) (bool, error) {
	<-ctx.Done()
	return false, ctx.Err()
}

func (*stalledEligibilityStore) ChunkTextSearchInWindow(ctx context.Context, _ string, _ graph.Scope, _ int, _ graph.DateWindow) ([]graph.ChunkSearchRow, error) {
	select {
	case <-time.After(75 * time.Millisecond):
		return []graph.ChunkSearchRow{{ID: "lexical-chunk", Text: "Expected passage"}}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func TestChunkLexicalSurvivesVectorProbeTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		defer cancel()
		emb := &denseQueryEmbedder{}
		hits, err := search.Query(ctx, &stalledEligibilityStore{}, emb, "fixture", "chunk", 1)
		if err != nil || len(hits) != 1 || hits[0].ID != "lexical-chunk" || emb.calls.Load() != 0 {
			t.Fatalf("hits=%v err=%v provider_calls=%d", hits, err, emb.calls.Load())
		}
	})
}

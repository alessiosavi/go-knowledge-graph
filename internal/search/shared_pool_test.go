package search_test

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/alessiosavi/go-knowledge-graph/internal/graph"
	"github.com/alessiosavi/go-knowledge-graph/internal/search"
)

type r3SharedConnectionStore struct {
	denseSearchStore
	inUse chan struct{}
}

type r3FailedLexicalStore struct {
	denseSearchStore
	probed bool
}

func (st *r3FailedLexicalStore) EntityVectorEligible(context.Context, string) (bool, error) {
	st.probed = true
	return false, nil
}

func (*r3FailedLexicalStore) EntityTextSearchIn(context.Context, string, graph.Scope, int) ([]graph.EntitySearchRow, error) {
	synctest.Wait()
	return nil, context.Canceled
}

func TestR3LexicalFailureSkipsOptionalProbe(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		st := &r3FailedLexicalStore{}
		hits, err := search.Query(t.Context(), st, &denseQueryEmbedder{}, "fixture", "entity", 1)
		synctest.Wait()
		if !errors.Is(err, context.Canceled) || len(hits) != 0 || st.probed {
			t.Fatalf("lexical failure: hits=%v, error=%v, optional readiness started=%t", hits, err, st.probed)
		}
	})
}

func (st *r3SharedConnectionStore) EntityVectorEligible(ctx context.Context, _ string) (bool, error) {
	st.inUse <- struct{}{}
	defer func() { <-st.inUse }()
	<-ctx.Done()
	return false, ctx.Err()
}

func (st *r3SharedConnectionStore) EntityTextSearchIn(ctx context.Context, _ string, _ graph.Scope, _ int) ([]graph.EntitySearchRow, error) {
	// Allow the already-launched probe to run first, as the scheduler may do.
	synctest.Wait()
	select {
	case st.inUse <- struct{}{}:
		defer func() { <-st.inUse }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	select {
	case <-time.After(75 * time.Millisecond):
		return []graph.EntitySearchRow{{ID: "lexical", Name: "Expected entity"}}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func TestR3OptionalProbeStarvesLexicalOnSharedPool(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
			defer cancel()
			var emb search.QueryEmbedder
			if enabled {
				emb = &denseQueryEmbedder{}
			}
			store := &r3SharedConnectionStore{inUse: make(chan struct{}, 1)}
			hits, err := search.Query(ctx, store, emb, "fixture", "entity", 1)
			if err != nil || len(hits) != 1 {
				t.Fatalf("optional probe=%t, one connection available: hits=%v err=%v", enabled, hits, err)
			}
		})
	}
}

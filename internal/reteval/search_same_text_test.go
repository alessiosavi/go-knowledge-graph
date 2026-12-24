package reteval

import (
	"context"
	"slices"
	"testing"

	"github.com/alessiosavi/go-knowledge-graph/internal/graph"
	"github.com/alessiosavi/go-knowledge-graph/internal/search"
)

type repeatedGoldStore struct{ gateStore }

func (*repeatedGoldStore) ChunkTextSearchInWindow(_ context.Context, _ string, _ graph.Scope, limit int, _ graph.DateWindow) ([]graph.ChunkSearchRow, error) {
	rows := []graph.ChunkSearchRow{
		{ID: "first", Text: "First passage."},
		{ID: "representative", Text: "Second passage."},
		{ID: "wanted", Text: "Second passage."},
	}
	return rows[:min(limit, len(rows))], nil
}

func TestRetrievalCountsSameTextAtRepresentativeRank(t *testing.T) {
	q := Question{Question: "sample passage", Kinds: []string{"chunk"}, Stratum: "global"}
	g := resolvedGold{anchors: [][]string{{"wanted"}}, items: [][]string{{"wanted"}}}
	got, err := runSearches(t.Context(), Deps{Store: &repeatedGoldStore{}}, q, g, []int{1, 2}, 3, graph.Scope{}, search.WithEvalLegOverrides(nil))
	if err != nil || len(got) != 1 {
		t.Fatalf("results=%+v err=%v", got, err)
	}
	r := got[0]
	if r.Recall["1"] != 0 || r.Recall["2"] != 1 || !slices.Equal(r.RanksAtK["2"], []int{2}) ||
		r.ItemRecall["2"] != 1 || r.MRR != 0.5 {
		t.Fatalf("result=%+v", r)
	}
}

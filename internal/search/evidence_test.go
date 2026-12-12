package search

import (
	"context"
	"slices"
	"testing"

	"github.com/alessiosavi/go-knowledge-graph/internal/graph"
)

type evidenceFixture struct {
	countingEntityStore
	fail  bool
	reads int
}

func (s *evidenceFixture) ChunkTextSearchInWindow(context.Context, string, graph.Scope, int, graph.DateWindow) ([]graph.ChunkSearchRow, error) {
	return []graph.ChunkSearchRow{{ID: "direct", DocID: "first", Domain: "shop", Text: "Lunaris design"}}, nil
}
func (s *evidenceFixture) EvidenceMode() string { return "" }
func (s *evidenceFixture) SearchEvidence(ctx context.Context, r graph.EvidenceRequest) ([]graph.EvidenceEdge, error) {
	s.reads++
	if s.fail {
		return nil, context.DeadlineExceeded
	}
	if _, ok := ctx.Deadline(); !ok || !slices.Equal(r.Entities, []string{"anchor"}) || !slices.Equal(r.Passages, []string{"direct"}) || r.Limit > 200 || r.Scope.Root != "shop" {
		return nil, context.Canceled
	}
	edges := []graph.EvidenceEdge{
		{From: "anchor", To: "bridge", Hop: 1, Passage: graph.ChunkSearchRow{ID: "first-hop", DocID: "second", Domain: "shop", Text: "Lunaris uses an adapter"}},
		{From: "anchor", To: "leak", Hop: 1, Passage: graph.ChunkSearchRow{ID: "foreign", DocID: "x", Domain: "other", Text: "out of scope"}},
	}
	if r.Hops == 2 {
		edges = append(edges, graph.EvidenceEdge{From: "bridge", To: "target", Hop: 2, Confirmed: true, Passage: graph.ChunkSearchRow{ID: "second-hop", DocID: "third", Domain: "shop", Text: "Adapters require ceramic mounts"}})
	}
	return edges, nil
}

func TestEvidenceJourney(t *testing.T) {
	for _, mode := range []string{"", "graph_one_hop", "graph_two_hop", "graph_ppr", "failure"} {
		s := &evidenceFixture{}
		s.text = []graph.EntitySearchRow{{Domain: "shop", Name: "Lunaris", ID: "anchor"}}
		s.fail = mode == "failure"
		override := map[string]bool{}
		if mode != "" {
			override[mode] = true
		}
		if s.fail {
			override["graph_ppr"] = true
		}
		hits, err := Query(t.Context(), s, nil, "Lunaris ceramic mounts", "auto", 8, InScope(graph.Exact("shop")), WithEvalLegOverrides(override), ReservePassage(nil))
		if err != nil {
			t.Fatal(err)
		}
		var passages []string
		for _, h := range hits {
			if h.Kind == "chunk" {
				passages = append(passages, h.ID)
				if h.Snippet == "" || h.DocID == "" {
					t.Fatal("ungrounded", h)
				}
			}
		}
		want := []string{"direct"}
		if mode != "" && !s.fail {
			want = append(want, "first-hop")
			if mode != "graph_one_hop" {
				want = append(want, "second-hop")
			}
		}
		if len(passages) != len(want) || passages[0] != "direct" || slices.Contains(passages, "foreign") || (s.reads == 0) != (mode == "") {
			t.Fatalf("%s: %v, reads %d", mode, passages, s.reads)
		}
		for _, id := range want {
			if !slices.Contains(passages, id) {
				t.Fatal(mode, id)
			}
		}
	}
}

func TestGraphDirectLookupAndCancellation(t *testing.T) {
	st := &evidenceFixture{}
	st.text = []graph.EntitySearchRow{{Domain: "shop", Name: "Lunaris", ID: "anchor"}}
	opts := []Option{InScope(graph.Exact("shop")), WithEvalLegOverrides(map[string]bool{"graph_ppr": true})}
	for _, query := range []string{"Lunaris", "other terms"} {
		if _, err := Query(t.Context(), st, nil, query, "auto", 8, opts...); err != nil || st.reads != 0 {
			t.Fatal(err, st.reads)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := Query(ctx, st, nil, "Lunaris adapter", "auto", 8, opts...); err != context.Canceled || st.reads != 0 {
		t.Fatal(err, st.reads)
	}
}

func TestGraphPersonalization(t *testing.T) {
	edges := []graph.EvidenceEdge{
		{From: "a", To: "b", Hop: 1, Passage: graph.ChunkSearchRow{ID: "first"}},
		{From: "b", To: "c", Hop: 1, Passage: graph.ChunkSearchRow{ID: "second"}},
	}
	for i := range 10 {
		seed, want := "a", "first"
		if i%2 == 1 {
			seed, want = "c", "second"
		}
		if got := rankEvidence(edges, []string{seed}, true); len(got) != 2 || got[0] != want {
			t.Fatal(seed, got)
		}
	}
}

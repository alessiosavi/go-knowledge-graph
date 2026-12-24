package search_test

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/alessiosavi/go-knowledge-graph/internal/graph"
	"github.com/alessiosavi/go-knowledge-graph/internal/search"
)

type repeatedPassageStore struct {
	vectorErrorStore
	lexical, dense                               []graph.ChunkSearchRow
	window                                       graph.DateWindow
	since                                        time.Time
	textLimit, entityLimit, annDepth, underfills int
}

func (s *repeatedPassageStore) candidates(rows []graph.ChunkSearchRow, scope graph.Scope, window graph.DateWindow, limit int) []graph.ChunkSearchRow {
	var out []graph.ChunkSearchRow
	for _, row := range rows {
		if !scope.Contains(row.Domain) || (window != (graph.DateWindow{}) &&
			(window != s.window || row.DocumentDate == nil || row.DocumentDate.Before(s.since))) {
			continue
		}
		out = append(out, row)
		if len(out) == limit {
			break
		}
	}
	return out
}

func (s *repeatedPassageStore) ChunkTextSearchInWindow(_ context.Context, _ string, scope graph.Scope, limit int, window graph.DateWindow) ([]graph.ChunkSearchRow, error) {
	s.textLimit = limit
	return s.candidates(s.lexical, scope, window, limit), nil
}

func (s *repeatedPassageStore) EntityTextSearchIn(_ context.Context, q string, _ graph.Scope, limit int) ([]graph.EntitySearchRow, error) {
	s.entityLimit = limit
	return []graph.EntitySearchRow{{ID: "entity", Name: q}}, nil
}

func (*repeatedPassageStore) EntityVectorEligible(context.Context, string) (bool, error) {
	return false, nil
}

func (*repeatedPassageStore) ChunkDenseEligible(context.Context, *bool, string, graph.Scope, graph.DateWindow) (bool, error) {
	return true, nil
}

func (s *repeatedPassageStore) ChunkDenseRound(_ context.Context, _ []float64, depth int, scope graph.Scope, window graph.DateWindow, _ string) ([]graph.ChunkDenseHit, error) {
	if s.annDepth == 0 {
		s.annDepth = depth
	}
	var out []graph.ChunkDenseHit
	for i, row := range s.candidates(s.dense, scope, window, depth) {
		out = append(out, graph.ChunkDenseHit{ChunkSearchRow: row, Distance: float64(i)})
	}
	return out, nil
}

func (s *repeatedPassageStore) ObserveChunkDenseUnderfill() { s.underfills++ }

type passageRef struct {
	ID    string `json:"id"`
	DocID string `json:"document_id"`
}

func passageRefs(t *testing.T, hit search.Hit) ([]passageRef, int) {
	t.Helper()
	raw, err := json.Marshal(hit)
	if err != nil {
		t.Fatal(err)
	}
	var out struct {
		Refs  []passageRef `json:"same_text"`
		Total int          `json:"same_text_total"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	return out.Refs, out.Total
}

func TestSameTextNormalizationAndEligibility(t *testing.T) {
	since := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	recent, old := since.AddDate(0, 0, 1), since.AddDate(0, 0, -1)
	window := searchWindow(t, "2026-01-01", "")
	first := graph.ChunkSearchRow{ID: "first", DocID: "main", Title: "Main", Domain: "parent", Text: "Dose: 1.5 mg.", DocumentDate: &recent}
	st := &repeatedPassageStore{window: window, since: since, lexical: []graph.ChunkSearchRow{
		first,
		{ID: "same-doc", DocID: "main", Domain: "parent", Text: "  Do<!-- note\ncontinued -->se:\t1.5\u00a0mg.   ", DocumentDate: &recent},
		{ID: "child", DocID: "child-doc", Domain: "child", Text: first.Text, DocumentDate: &recent},
		{ID: "old", Domain: "child", Text: first.Text, DocumentDate: &old},
		{ID: "outside", Domain: "other", Text: first.Text, DocumentDate: &recent},
		{ID: "digits", Domain: "parent", Text: "Dose: 15 mg.", DocumentDate: &recent},
		{ID: "punctuation", Domain: "parent", Text: "Dose: 1.5 mg!", DocumentDate: &recent},
		{ID: "case", Domain: "parent", Text: "dose: 1.5 mg.", DocumentDate: &recent},
	}}
	st.dense = []graph.ChunkSearchRow{st.lexical[3], st.lexical[4], first}
	hits, err := search.Query(t.Context(), st, &denseQueryEmbedder{}, "dose", "chunk", 8,
		search.InScope(graph.Scope{Root: "parent", Domains: []string{"parent", "child"}}), search.InDateWindow(window))
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, hit := range hits {
		ids = append(ids, hit.ID)
	}
	if !slices.Equal(ids, []string{"first", "digits", "punctuation", "case"}) {
		t.Fatalf("hits = %v", ids)
	}
	refs, total := passageRefs(t, hits[0])
	if total != 2 || !slices.Equal(refs, []passageRef{{"same-doc", "main"}, {"child", "child-doc"}}) ||
		hits[0].Title != first.Title || hits[0].DocID != first.DocID || hits[0].Score != 2*search.RRF(0) ||
		hits[0].Snippet != search.Snippet(first.Text, "dose") {
		t.Fatalf("winner = %+v, refs = %v, total = %d", hits[0], refs, total)
	}
}

func TestSameTextDepthRankAndOverride(t *testing.T) {
	st := &repeatedPassageStore{}
	for i := range 200 {
		row := graph.ChunkSearchRow{ID: fmt.Sprintf("chunk-%03d", i), DocID: fmt.Sprintf("doc-%03d", i), Text: fmt.Sprintf("Passage %d.", i)}
		if i < 25 {
			row.Text = "Repeated passage."
		}
		st.lexical = append(st.lexical, row)
	}
	st.dense = append(slices.Clone(st.lexical[1:25]), st.lexical[0])
	legs := map[string]int{}
	hits, err := search.Query(t.Context(), st, &denseQueryEmbedder{}, "passage", "chunk", 100, search.ObserveLegs(func(leg string, n int) { legs[leg] = n }))
	// The 100 fetched passages hold 25 copies of one text.
	if err != nil || len(hits) != 76 || st.textLimit != 100 || st.annDepth != 500 || st.underfills != 1 ||
		legs["chunk_bm25"] != 100 || legs["chunk_dense"] != 25 {
		t.Fatalf("hits=%d lexical depth=%d ANN depth=%d underfills=%d legs=%v err=%v", len(hits), st.textLimit, st.annDepth, st.underfills, legs, err)
	}
	refs, total := passageRefs(t, hits[0])
	if hits[0].ID != "chunk-001" || hits[0].Score != search.RRF(1)+search.RRF(0) || total != 24 || len(refs) != 20 ||
		refs[0].ID != "chunk-002" || refs[9].ID != "chunk-000" || refs[19].ID != "chunk-020" {
		t.Fatalf("hit=%+v refs=%v total=%d", hits[0], refs, total)
	}
	st.annDepth, st.underfills = 0, 0
	off := search.WithEvalLegOverrides(map[string]bool{"chunk_same_text": false})
	old, err := search.Query(t.Context(), st, &denseQueryEmbedder{}, "passage", "chunk", 2, off)
	if err != nil || len(old) != 2 || st.textLimit != 2 || st.annDepth != 10 || st.underfills != 0 ||
		old[0].ID != "chunk-001" || old[1].ID != "chunk-000" || old[1].Score != search.RRF(0) {
		t.Fatalf("legacy hits=%+v lexical depth=%d ANN depth=%d underfills=%d err=%v", old, st.textLimit, st.annDepth, st.underfills, err)
	}
	if refs, total := passageRefs(t, old[0]); len(refs) != 0 || total != 0 {
		t.Fatalf("disabled: refs=%v total=%d", refs, total)
	}
	st.lexical, st.dense = st.lexical[25:28], st.lexical[25:28]
	on, err := search.Query(t.Context(), st, &denseQueryEmbedder{}, "passage", "chunk", 3)
	if err != nil {
		t.Fatal(err)
	}
	old, err = search.Query(t.Context(), st, &denseQueryEmbedder{}, "passage", "chunk", 3, off)
	if err != nil || !reflect.DeepEqual(on, old) {
		t.Fatalf("unique candidates: on=%+v off=%+v err=%v", on, old, err)
	}
}

func TestSameTextMixedReservesGroupedPassage(t *testing.T) {
	rows := []graph.ChunkSearchRow{{ID: "first", Text: "Sample text."}, {ID: "second", Text: "Sample text."}}
	st := &repeatedPassageStore{lexical: rows, dense: rows}
	var reserved search.Hit
	hits, err := search.Query(t.Context(), st, &denseQueryEmbedder{}, "exact entity", "auto", 2,
		search.ReservePassage(func(h search.Hit) { reserved = h }))
	if err != nil || len(hits) != 2 || hits[0].ID != "entity" || hits[1].ID != "first" || !reflect.DeepEqual(reserved, hits[1]) ||
		st.entityLimit != 2 || st.textLimit != 2 || st.annDepth != 10 || st.underfills != 0 {
		t.Fatalf("hits=%+v reserved=%+v entity limit=%d text limit=%d ANN depth=%d underfills=%d err=%v", hits, reserved, st.entityLimit, st.textLimit, st.annDepth, st.underfills, err)
	}
	refs, total := passageRefs(t, reserved)
	if total != 1 || !slices.Equal(refs, []passageRef{{ID: "second"}}) {
		t.Fatalf("refs=%v total=%d", refs, total)
	}
}

// Grouping keeps the ranking of an ungrouped search: every passage that search
// shows stays reachable, and candidates below the cut fill the freed places.
func TestSameTextKeepsUngroupedRanking(t *testing.T) {
	row := func(id, text string) graph.ChunkSearchRow { return graph.ChunkSearchRow{ID: id, Text: text} }
	for _, tc := range []struct {
		name           string
		lexical, dense []graph.ChunkSearchRow
		limit          int
		off, on        []string
	}{
		{"unique_texts", []graph.ChunkSearchRow{row("a", "A."), row("b", "B.")}, []graph.ChunkSearchRow{row("c", "C."), row("b", "B.")}, 1, []string{"a"}, []string{"a"}},
		{"freed_place", []graph.ChunkSearchRow{row("a", "A."), row("b", "A.")}, []graph.ChunkSearchRow{row("a", "A."), row("c", "C.")}, 2, []string{"a", "b"}, []string{"a", "c"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := &repeatedPassageStore{lexical: tc.lexical, dense: tc.dense}
			for group, want := range map[bool][]string{false: tc.off, true: tc.on} {
				hits, err := search.Query(t.Context(), st, &denseQueryEmbedder{}, "sample", "chunk", tc.limit,
					search.WithEvalLegOverrides(map[string]bool{"chunk_same_text": group}))
				var ids []string
				for _, hit := range hits {
					ids = append(ids, hit.ID)
				}
				if err != nil || !slices.Equal(ids, want) {
					t.Fatalf("group=%t hits=%v err=%v, want %v", group, ids, err, want)
				}
			}
		})
	}
}

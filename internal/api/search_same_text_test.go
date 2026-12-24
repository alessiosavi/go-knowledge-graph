package api

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/alessiosavi/go-knowledge-graph/internal/graph"
)

type repeatedPassageAPIStore struct{ graphStore }

func (repeatedPassageAPIStore) ResolveScope(_ context.Context, slug string) (graph.Scope, error) {
	return graph.Exact(slug), nil
}

func (repeatedPassageAPIStore) ChunkTextSearchInWindow(context.Context, string, graph.Scope, int, graph.DateWindow) ([]graph.ChunkSearchRow, error) {
	return []graph.ChunkSearchRow{
		{ID: "c1", DocID: "d1", Title: "Guide one", Text: "Sample passage."},
		{ID: "c2", DocID: "d2", Title: "Guide two", Text: "Sample passage."},
		{ID: "c3", DocID: "d3", Title: "Guide three", Text: "Other passage."},
	}, nil
}

func TestSearchSameTextRESTJSON(t *testing.T) {
	s := &Server{store: repeatedPassageAPIStore{}}
	r := doJSON(t, s.Handler(), http.MethodPost, "/v1/search", `{"query":"passage","kind":"chunk","limit":2}`)
	if r.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", r.Code, r.Body)
	}
	got := decode[struct{ Hits []map[string]json.RawMessage }](t, r)
	if len(got.Hits) != 2 || string(got.Hits[0]["id"]) != `"c1"` || string(got.Hits[0]["same_text_total"]) != "1" ||
		string(got.Hits[0]["same_text"]) != `[{"id":"c2","document_id":"d2"}]` ||
		string(got.Hits[1]["id"]) != `"c3"` || got.Hits[1]["same_text"] != nil || got.Hits[1]["same_text_total"] != nil {
		t.Fatalf("body=%s", r.Body)
	}
}

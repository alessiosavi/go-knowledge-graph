package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/alessiosavi/go-knowledge-graph/internal/chunkread"
	"github.com/alessiosavi/go-knowledge-graph/internal/graph"
)

type repeatedPassageToolStore struct {
	productSearchToolStore
}

func (s *repeatedPassageToolStore) ChunkNeighbourhood(_ context.Context, id string, _ int) (graph.Chunk, []graph.Chunk, error) {
	for _, row := range s.chunks {
		if row.ID == id {
			return graph.Chunk{ID: id, DocID: row.DocID, Domain: row.Domain, Text: row.Text, DocumentTitle: row.Title}, nil, nil
		}
	}
	return graph.Chunk{}, nil, graph.ErrNotFound
}

func (s *repeatedPassageToolStore) DocumentProductLinks(_ context.Context, ids []string) (map[string]graph.DocumentProductLinks, error) {
	docs := make(map[string]graph.DocumentProductLinks, len(ids))
	for _, id := range ids {
		docs[id] = graph.DocumentProductLinks{Status: graph.StatusDone, Refs: []graph.Product{
			{ID: "item-" + id, Store: "fixture.invalid", ProductID: "fixture.invalid:" + id},
		}}
	}
	return docs, nil
}

func (*repeatedPassageToolStore) LoadProductMentionIndex(context.Context) (*graph.ProductMentionIndex, error) {
	return graph.BuildProductMentionIndex(nil), nil
}

type repeatedPassageWire struct {
	Hits []struct {
		ID      string `json:"id"`
		Snippet string `json:"snippet"`
		Total   int    `json:"same_text_total"`
		Refs    []struct {
			ID    string `json:"id"`
			DocID string `json:"document_id"`
			Title string `json:"title"`
		} `json:"same_text"`
	} `json:"hits"`
}

func TestAgentSameTextOpensSeventhPassage(t *testing.T) {
	st := &repeatedPassageToolStore{}
	for i := 1; i <= 7; i++ {
		doc := fmt.Sprintf("%032x", i)
		st.chunks = append(st.chunks, graph.ChunkSearchRow{ID: doc + "-c0", DocID: doc, Title: fmt.Sprintf("Guide %d", i), Text: "Sample passage."})
	}
	s := &Server{store: st}
	value, err := s.execTool(t.Context(), "search", json.RawMessage(`{"query":"sample","kind":"chunk","limit":7}`))
	if err != nil {
		t.Fatal(err)
	}
	out := unmarshalResult[repeatedPassageWire](t, value)
	if len(out.Hits) != 1 || len(out.Hits[0].Refs) != 6 || out.Hits[0].Total != 6 {
		t.Fatalf("search result = %+v", out)
	}
	ref := out.Hits[0].Refs[5]
	seventh := fmt.Sprintf("%032x", 7)
	if ref.ID != seventh+"-c0" || ref.DocID != seventh || ref.Title != "" {
		t.Fatalf("seventh passage reference = %+v", ref)
	}
	seen := newSeenIndex()
	seen.record("search", value)
	view := askViewRun{documents: map[string]string{}, titles: map[string]string{}}
	view.record(EvidenceItem{Tool: "search"}, value)
	if !seen.Chunk(ref.ID) || view.documents[ref.ID] != ref.DocID || view.titles[ref.DocID] != "Guide 7" {
		t.Fatalf("reference visibility: seen=%t view=%+v", seen.Chunk(ref.ID), view)
	}
	if rendered := view.render(t.Context(), answerRun{Seen: seen, Text: "Read this [[" + ref.ID + "]]."}); rendered != "Read this [Guide 7]." {
		t.Fatalf("rendered citation = %q", rendered)
	}
	opened, err := s.execTool(t.Context(), "get_chunks", json.RawMessage(fmt.Sprintf(`{"ids":[%q]}`, ref.ID)))
	if err != nil {
		t.Fatal(err)
	}
	chunks := opened.(chunkread.Result).Chunks
	if len(chunks) != 1 || chunks[0].DocID != ref.DocID || chunks[0].Products == nil ||
		len(*chunks[0].Products) != 1 || (*chunks[0].Products)[0].ProductID != "fixture.invalid:"+seventh {
		t.Fatalf("opened passage = %+v", chunks)
	}
}

func TestAgentSameTextDropsLastReferencesBeforeHits(t *testing.T) {
	for _, name := range []string{"fit", "generic", "remaining_context"} {
		t.Run(name, func(t *testing.T) {
			st := &repeatedPassageToolStore{}
			for i := range 22 {
				row := graph.ChunkSearchRow{ID: fmt.Sprintf("chunk-%02d", i), DocID: strings.Repeat("x", 130), Text: "Sample first passage."}
				if i < 2 {
					row.Title = strings.Repeat("a", 15000)
				}
				if i == 1 {
					row.Text = "Sample second passage."
				}
				st.chunks = append(st.chunks, row)
			}
			s := &Server{store: st}
			args := `{"query":"sample","kind":"chunk","limit":22}`
			value, err := s.toolSearch(t.Context(), json.RawMessage(args))
			if err != nil {
				t.Fatal(err)
			}
			var raw []byte
			if name == "fit" {
				var fitted searchOut
				fitted, err = fitSearchHits(value.(searchOut))
				if err != nil {
					t.Fatal(err)
				}
				raw, err = json.Marshal(fitted)
				if err != nil {
					t.Fatal(err)
				}
			} else {
				transcript := toolTranscript{}
				if name == "remaining_context" {
					transcript.limitToolResults = true
					transcript.bytes = s.contextBudgetBytes() - toolResultCap + 1024
				}
				call := toolCall{ID: "read"}
				call.Function.Name, call.Function.Arguments = "search", args
				results, err := s.runToolBatch(t.Context(), []toolCall{call}, &transcript, nil)
				if err != nil {
					t.Fatal(err)
				}
				raw = []byte(results[0])
			}
			var got repeatedPassageWire
			if err := json.Unmarshal(raw, &got); err != nil {
				t.Fatalf("result size=%d: %v", len(raw), err)
			}
			if len(raw) > toolResultCap || len(got.Hits) != 2 || got.Hits[0].Total != 20 ||
				len(got.Hits[0].Refs) == 0 || len(got.Hits[0].Refs) >= 20 ||
				got.Hits[0].Snippet != "Sample first passage." || got.Hits[1].Snippet != "Sample second passage." {
				t.Fatalf("size=%d hits=%+v", len(raw), got.Hits)
			}
			for i, ref := range got.Hits[0].Refs {
				if ref.ID != fmt.Sprintf("chunk-%02d", i+2) {
					t.Fatalf("reference at %d = %s", i, ref.ID)
				}
			}
		})
	}
}

// The model picks the search kind from the search description. Mentioning
// passages there draws it away from product searches.
func TestSameTextIsExplainedWherePassagesAreRead(t *testing.T) {
	for _, def := range toolDefs() {
		wire, err := json.Marshal(def.Function)
		if err != nil {
			t.Fatal(err)
		}
		if got, want := strings.Contains(string(wire), "same_text"), def.Function.Name == "get_chunks"; got != want {
			t.Errorf("%s mentions same_text: %t, want %t", def.Function.Name, got, want)
		}
	}
}

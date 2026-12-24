package mcp

import (
	"encoding/json"
	"maps"
	"strings"
	"testing"

	"github.com/alessiosavi/go-knowledge-graph/internal/config"
	"github.com/alessiosavi/go-knowledge-graph/internal/graph/graphtest"
)

func TestDateWindowMCP(t *testing.T) {
	f := graphtest.DatedEvidence(t)
	cs := connectInMemory(t, config.Config{}, f.Store, nil)
	for _, tool := range []struct {
		name, field, idKey string
		args               map[string]any
	}{
		{"search", "hits", "document_id", map[string]any{"query": f.Domain, "kind": "chunk", "domain": f.Domain}},
		{"get_entity", "facts", "doc_id", map[string]any{"id": f.EntityID}},
		{"traverse", "edges", "doc_id", map[string]any{"entity": f.EntityID}},
		{"list_documents", "documents", "id", map[string]any{"domain": f.Domain}},
	} {
		t.Run(tool.name, func(t *testing.T) {
			for _, tc := range []struct {
				name, since, until, wantID, wantError string
			}{
				{name: "since", since: "2026-03-01", wantID: f.NewID},
				{name: "until", until: "2024-03-01", wantID: f.OldID},
				{name: "both", since: "2024-03-01T18:00:00+01:00", until: "2024-03-01", wantID: f.OldID},
				{name: "bad_since", since: "yesterday", wantError: "since must be YYYY-MM-DD"},
				{name: "bad_until", until: "yesterday", wantError: "until must be YYYY-MM-DD"},
				{name: "inverted", since: "2026-03-01", until: "2024-03-01", wantError: "since must be at or before until"},
			} {
				t.Run(tc.name, func(t *testing.T) {
					args := maps.Clone(tool.args)
					if tc.since != "" {
						args["since"] = tc.since
					}
					if tc.until != "" {
						args["until"] = tc.until
					}
					res := callTool(t, cs, tool.name, args)
					if tc.wantError != "" {
						if detail := toolErrorText(res); !res.IsError || !strings.Contains(detail, tc.wantError) {
							t.Fatalf("tool error = %t, detail = %q, want %q", res.IsError, detail, tc.wantError)
						}
						return
					}
					out := structured[map[string]json.RawMessage](t, res)
					var rows []map[string]any
					if err := json.Unmarshal(out[tool.field], &rows); err != nil {
						t.Fatal(err)
					}
					if len(rows) != 1 || rows[0][tool.idKey] != tc.wantID {
						t.Fatalf("%s = %v, want one row from %s", tool.field, rows, tc.wantID)
					}
				})
			}
		})
	}
}

func TestSearchSameTextMCPJSON(t *testing.T) {
	f := graphtest.DatedEvidence(t)
	cs := connectInMemory(t, config.Config{}, f.Store, nil)
	args := map[string]any{"query": f.Domain, "kind": "chunk", "domain": f.Domain}
	res := callTool(t, cs, "search", args)
	got := structured[struct{ Hits []map[string]json.RawMessage }](t, res)
	if len(got.Hits) != 1 || string(got.Hits[0]["same_text_total"]) != "1" {
		t.Fatalf("grouped hits=%+v", got)
	}
	var refs []map[string]string
	if err := json.Unmarshal(got.Hits[0]["same_text"], &refs); err != nil || len(refs) != 1 || len(refs[0]) != 2 {
		t.Fatalf("references=%+v err=%v", refs, err)
	}
	winner, other := f.OldID, f.NewID
	if string(got.Hits[0]["document_id"]) == `"`+f.NewID+`"` {
		winner, other = other, winner
	}
	if string(got.Hits[0]["document_id"]) != `"`+winner+`"` || refs[0]["document_id"] != other || refs[0]["id"] != other+"-c0" {
		t.Fatalf("winner=%s references=%+v", got.Hits[0]["document_id"], refs)
	}
	args["since"] = "2026-01-01"
	windowed := structured[struct{ Hits []map[string]json.RawMessage }](t, callTool(t, cs, "search", args))
	if len(windowed.Hits) != 1 || windowed.Hits[0]["same_text"] != nil || windowed.Hits[0]["same_text_total"] != nil {
		t.Fatalf("windowed hits=%+v", windowed)
	}
}

func TestSearchSameTextMCPOutputSchema(t *testing.T) {
	cs := connectInMemory(t, config.Config{}, nil, nil)
	tools, err := cs.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range tools.Tools {
		if tool.Name != "search" {
			continue
		}
		type schema struct {
			Properties map[string]schema
			Items      *schema
		}
		var out schema
		raw, err := json.Marshal(tool.OutputSchema)
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatal(err)
		}
		hits := out.Properties["hits"].Items
		if hits == nil {
			t.Fatalf("missing hits in %s", raw)
		}
		ref := hits.Properties["same_text"].Items
		_, hasTotal := hits.Properties["same_text_total"]
		if ref == nil || !hasTotal || !strings.Contains(tool.Description, "same_text lists other passages") {
			t.Fatalf("output schema=%s description=%s", raw, tool.Description)
		}
		_, hasID := ref.Properties["id"]
		_, hasDocumentID := ref.Properties["document_id"]
		if len(ref.Properties) != 2 || !hasID || !hasDocumentID {
			t.Fatalf("unexpected reference fields: %v", ref.Properties)
		}
		return
	}
	t.Fatal("search tool missing")
}

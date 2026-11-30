package mcp

import (
	"encoding/json"
	"strings"
	"testing"

	mcpgo "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/alessiosavi/go-knowledge-graph/internal/config"
	"github.com/alessiosavi/go-knowledge-graph/internal/graph"
	"github.com/alessiosavi/go-knowledge-graph/internal/graph/graphtest"
)

func TestMCPDomainScope(t *testing.T) {
	f := graphtest.DomainScope(t)
	cs := connectInMemory(t, config.Config{}, f.Store, nil)
	calls := []struct {
		name string
		args map[string]any
	}{
		{"search", map[string]any{"query": f.Word, "kind": "auto"}},
		{"list_documents", nil},
		{"status", nil},
	}
	call := func(t *testing.T, name string, args map[string]any, slug string) *mcpgo.CallToolResult {
		t.Helper()
		params := make(map[string]any, len(args)+1)
		for k, v := range args {
			params[k] = v
		}
		if slug != "" {
			params["domain"] = slug
		}
		return callTool(t, cs, name, params)
	}
	payload := func(t *testing.T, res *mcpgo.CallToolResult) string {
		t.Helper()
		return string(structured[json.RawMessage](t, res))
	}
	before := map[string]string{}
	for _, c := range calls {
		before[c.name] = payload(t, call(t, c.name, c.args, f.First))
	}
	before["id"] = payload(t, call(t, "status", map[string]any{"document_id": f.Documents[f.First]}, f.First))
	f.Link()
	for _, c := range calls {
		t.Run(c.name, func(t *testing.T) {
			for _, tc := range []struct {
				name, slug string
				want       []string
			}{
				{"parent", f.Parent, []string{f.Parent, f.First, f.Second}},
				{"child", f.First, []string{f.First}},
				{"omitted", "", []string{f.Parent, f.First, f.Second, f.Other}},
				{"unknown", f.Unknown, nil},
				{"known-empty", f.Empty, nil},
				{"invalid", "BAD", nil},
			} {
				t.Run(tc.name, func(t *testing.T) {
					res := call(t, c.name, c.args, tc.slug)
					if tc.name == "invalid" {
						want := map[string]string{
							"search":         `search: invalid domain slug "BAD"`,
							"list_documents": `list documents: graph: invalid domain slug "BAD"`,
							"status":         "invalid domain slug",
						}
						if !res.IsError || toolErrorText(res) != want[c.name] {
							t.Fatalf("error = %q, want %q", toolErrorText(res), want[c.name])
						}
						return
					}
					out := structured[struct {
						Hits      []searchHit
						Documents []documentOut
					}](t, res)
					counts := map[string]int{}
					perDomain := 1
					if c.name == "search" {
						perDomain = 2
						for _, hit := range out.Hits {
							counts[hit.Domain]++
						}
					} else {
						for _, doc := range out.Documents {
							if tc.slug != "" || f.Documents[doc.Domain] == doc.ID {
								counts[doc.Domain]++
							}
						}
					}
					if len(counts) != len(tc.want) {
						t.Fatalf("domains = %v, want %v", counts, tc.want)
					}
					for _, slug := range tc.want {
						if counts[slug] != perDomain {
							t.Fatalf("domains = %v, want %d results for %s", counts, perDomain, slug)
						}
					}
					if tc.name == "child" && payload(t, res) != before[c.name] {
						t.Fatalf("child payload changed after linking: %s -> %s", before[c.name], payload(t, res))
					}
				})
			}
		})
	}
	for _, tc := range []struct {
		name, scope, documentDomain string
		found                       bool
	}{
		{"child in parent", f.Parent, f.First, true},
		{"root in parent", f.Parent, f.Parent, true},
		{"unrelated in parent", f.Parent, f.Other, false},
		{"sibling in child", f.First, f.Second, false},
		{"omitted", "", f.First, true},
		{"unknown", f.Unknown, f.First, false},
		{"known-empty", f.Empty, f.First, false},
	} {
		t.Run("status-id/"+tc.name, func(t *testing.T) {
			id := f.Documents[tc.documentDomain]
			res := call(t, "status", map[string]any{"document_id": id}, tc.scope)
			if !tc.found {
				if !res.IsError || toolErrorText(res) != graph.ErrNotFound.Error() {
					t.Fatalf("out-of-scope status: %v", res)
				}
				return
			}
			rows := structured[statusOut](t, res).Documents
			if len(rows) != 1 || rows[0].ID != id || rows[0].Domain != tc.documentDomain {
				t.Fatalf("status = %+v", rows)
			}
			if tc.documentDomain == f.First && payload(t, res) != before["id"] {
				t.Fatalf("status bytes changed: %s -> %s", before["id"], payload(t, res))
			}
		})
	}
}

func TestMCPSearchShortcutsBeforeScopeResolution(t *testing.T) {
	// A store with no driver fails on any attempted read.
	cs := connectInMemory(t, config.Config{}, &graph.Store{}, nil)
	for _, kind := range []string{"auto", "entity", "chunk"} {
		res := callTool(t, cs, "search", map[string]any{"query": "!?*", "kind": kind, "domain": "parent"})
		if got := string(structured[json.RawMessage](t, res)); got != `{"hits":[]}` {
			t.Errorf("%s payload = %s", kind, got)
		}
	}
	for _, tc := range []struct{ since, domain, want string }{
		{"", "BAD", `search: invalid domain slug "BAD"`},
		{"wrong", "BAD", "since"},
	} {
		res := callTool(t, cs, "search", map[string]any{"query": "!?*", "since": tc.since, "domain": tc.domain})
		if !res.IsError || !strings.Contains(toolErrorText(res), tc.want) {
			t.Errorf("search error = %q, want %q", toolErrorText(res), tc.want)
		}
	}
}

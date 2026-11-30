package mcp

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/alessiosavi/go-knowledge-graph/internal/chunkread"
	"github.com/alessiosavi/go-knowledge-graph/internal/config"
	"github.com/alessiosavi/go-knowledge-graph/internal/graph"
	"github.com/alessiosavi/go-knowledge-graph/internal/graph/graphtest"
)

func TestMCPEntityAndChunkDomainHierarchy(t *testing.T) {
	f := graphtest.DomainScope(t)
	cs := connectInMemory(t, config.Config{}, f.Store, nil)
	firstKey := graph.DomainKey(f.First, f.Word)
	secondKey := graph.DomainKey(f.Second, f.Word)
	firstChunk, secondChunk := f.Documents[f.First]+"-c0", f.Documents[f.Second]+"-c0"
	slugs := []string{f.First, f.Second, f.Parent, f.Other}
	chunks := []string{firstChunk, secondChunk, f.Documents[f.Parent] + "-c0", f.Documents[f.Other] + "-c0"}
	selectors := []struct {
		tool, arg string
		before    json.RawMessage
	}{
		{tool: "get_entity", arg: "id"},
		{tool: "traverse", arg: "entity"},
	}
	for i, tc := range selectors {
		if res := callTool(t, cs, tc.tool, map[string]any{tc.arg: firstKey, "domain": f.Parent}); !res.IsError {
			t.Fatalf("%s: unlinked parent accepted a child: %+v", tc.tool, res)
		}
		res := callTool(t, cs, tc.tool, map[string]any{tc.arg: firstKey, "domain": f.First})
		selectors[i].before = structured[json.RawMessage](t, res)
	}
	chunksBefore := structured[json.RawMessage](t, callTool(t, cs, "get_chunks", map[string]any{"ids": chunks, "domain": f.First}))
	f.Link()
	for _, tc := range selectors {
		t.Run(tc.tool, func(t *testing.T) {
			for _, slug := range []string{f.Parent, f.First} {
				res := callTool(t, cs, tc.tool, map[string]any{tc.arg: firstKey, "domain": slug})
				if got := structured[json.RawMessage](t, res); string(got) != string(tc.before) {
					t.Errorf("scope %s: bytes = %s, want %s", slug, got, tc.before)
				}
			}
			if res := callTool(t, cs, tc.tool, map[string]any{tc.arg: secondKey, "domain": f.First}); !res.IsError {
				t.Fatalf("child scope accepted a sibling start: %+v", res)
			}
		})
	}
	t.Run("get_chunks", func(t *testing.T) {
		out := structured[chunkread.Result](t, callTool(t, cs, "get_chunks", map[string]any{"ids": chunks, "domain": f.Parent}))
		if len(out.Chunks) != 3 || !slices.Equal(out.Meta.Missing, chunks[3:]) {
			t.Fatalf("parent chunks = %+v", out)
		}
		for i, slug := range slugs[:3] {
			if out.Chunks[i].ID != chunks[i] || out.Chunks[i].DocID != f.Documents[slug] {
				t.Errorf("chunk %d = %+v, want id %s in document %s", i, out.Chunks[i], chunks[i], f.Documents[slug])
			}
		}
		res := callTool(t, cs, "get_chunks", map[string]any{"ids": chunks, "domain": f.First})
		if got := structured[json.RawMessage](t, res); string(got) != string(chunksBefore) {
			t.Errorf("child scope bytes = %s, want %s", got, chunksBefore)
		}
	})
}

func TestMCPNameLookupExactAndFoldAcrossMembers(t *testing.T) {
	f := graphtest.DomainScope(t)
	graphtest.SeedFoldScopes(t, "@"+f.Second)
	ctx := t.Context()
	name := "Scope-" + f.Word
	foldKey := graph.DomainKey(f.Second, graph.EntityKey(name))
	doc := f.Documents[f.Second]
	if err := f.Store.PutChunks(ctx, doc, []graph.Chunk{{Text: name}, {Seq: 1, Text: name}}); err != nil {
		t.Fatal(err)
	}
	// The fold candidate has two mentions and should outrank the two exact hits.
	for _, suffix := range []string{"-c0", "-c1"} {
		err := f.Store.UpsertExtractionOpts(ctx, doc, doc+suffix, "mock",
			[]graph.EntityUpsert{{Key: foldKey, Name: name}}, nil, graph.WriteOptions{Domain: f.Second})
		if err != nil {
			t.Fatal(err)
		}
	}
	// Replace the query name on the other members with the fold's exact form.
	query := "Scope" + f.Word
	var exactIDs []string
	for _, slug := range []string{f.First, f.Parent} {
		key := graph.DomainKey(slug, graph.EntityKey(query))
		exactIDs = append(exactIDs, graph.EntityID(key))
		doc := f.Documents[slug]
		err := f.Store.UpsertExtractionOpts(ctx, doc, doc+"-c0", "mock",
			[]graph.EntityUpsert{{Key: key, Name: query}}, nil, graph.WriteOptions{Domain: slug})
		if err != nil {
			t.Fatal(err)
		}
	}
	// Pin the counts the ranking relies on (extraction does not maintain them).
	graphtest.SetMentionCounts(t, map[string]int{
		foldKey: 2,
		graph.DomainKey(f.First, graph.EntityKey(query)):  1,
		graph.DomainKey(f.Parent, graph.EntityKey(query)): 1,
	})
	rootID := exactIDs[1]
	slices.Sort(exactIDs)
	cs := connectInMemory(t, config.Config{}, f.Store, nil)
	call := func(slug string) map[string]any {
		return map[string]any{"name": query, "domain": slug}
	}
	before := structured[entityOut](t, callTool(t, cs, "get_entity", call(f.Parent)))
	if before.ID != rootID || before.Match != "" {
		t.Errorf("unlinked parent name lookup = %+v, want exact hit %s", before, rootID)
	}
	f.Link()
	result := structured[candidatesOut](t, callTool(t, cs, "get_entity", call(f.Parent)))
	want := append([]string{graph.EntityID(foldKey)}, exactIDs...)
	if len(result.Candidates) != len(want) {
		t.Fatalf("parent candidates = %+v, want %v", result.Candidates, want)
	}
	for i, c := range result.Candidates {
		if c.ID != want[i] || (c.Match == graph.EntityMatchFold) != (i == 0) {
			t.Errorf("candidate %d = %+v, want id %s, fold=%t", i, c, want[i], i == 0)
		}
	}
	fold := structured[entityOut](t, callTool(t, cs, "get_entity", call(f.Second)))
	if fold.ID != want[0] || fold.Match != graph.EntityMatchFold {
		t.Errorf("child name lookup = %+v, want fold hit %s", fold, want[0])
	}
}

func TestMCPEntityChunkValidationBeforeScopeResolution(t *testing.T) {
	// Any graph read with this store would fail before returning a tool result.
	cs := connectInMemory(t, config.Config{}, &graph.Store{}, nil)
	for _, tc := range []struct {
		tool string
		args map[string]any
		want string
	}{
		{"get_entity", map[string]any{"domain": "parent"}, "id or name is required"},
		{"get_entity", map[string]any{"domain": "BAD", "id": "x"}, `entity x: graph: invalid domain slug "BAD"`},
		{"get_entity", map[string]any{"domain": "BAD", "name": "x"}, `graph: invalid domain slug "BAD"`},
		{"traverse", map[string]any{"domain": "parent", "entity": "x", "depth": 3}, "depth must be 1 or 2, got 3"},
		{"traverse", map[string]any{"domain": "BAD", "entity": "x"}, `graph: invalid domain slug "BAD"`},
		{"get_chunks", map[string]any{"domain": "parent", "ids": []string{}}, "ids must hold 1–20 chunk ids"},
		{"get_chunks", map[string]any{"domain": "BAD", "ids": []string{"x"}}, "invalid domain slug"},
	} {
		res := callTool(t, cs, tc.tool, tc.args)
		if msg := toolErrorText(res); !res.IsError || msg != tc.want {
			t.Errorf("%s %v: error %q, want %q", tc.tool, tc.args, msg, tc.want)
		}
	}
}

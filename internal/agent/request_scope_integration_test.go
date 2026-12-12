package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"testing"

	"github.com/alessiosavi/go-knowledge-graph/internal/chunkread"
	"github.com/alessiosavi/go-knowledge-graph/internal/graph"
	"github.com/alessiosavi/go-knowledge-graph/internal/graph/graphtest"
)

func TestAgentTypedReadsHierarchy(t *testing.T) {
	f := graphtest.DomainScope(t)
	f.Link()
	first, second, other := f.Documents[f.First], f.Documents[f.Second], f.Documents[f.Other]
	firstChunk, secondChunk := first+"-c0", second+"-c0"
	entityA := graph.EntityID(graph.DomainKey(f.First, f.Word))
	entityB := graph.EntityID(graph.DomainKey(f.Second, f.Word))
	entityOther := graph.EntityID(graph.DomainKey(f.Other, f.Word))
	cases := []struct {
		call    scriptedCall
		want    []string
		exclude string
	}{
		{scriptedCall{"search", "search", fmt.Sprintf(`{"query":%q,"kind":"chunk"}`, f.Word)}, []string{firstChunk, secondChunk}, other},
		{scriptedCall{"chunks", "get_chunks", fmt.Sprintf(`{"ids":[%q,%q],"with_products":false}`, firstChunk, secondChunk)}, []string{firstChunk, secondChunk}, other},
		{scriptedCall{"name", "get_entity", fmt.Sprintf(`{"name":%q}`, f.Word)}, []string{entityA, entityB}, entityOther},
		{scriptedCall{"entity", "get_entity", fmt.Sprintf(`{"id":%q}`, entityA)}, []string{entityA}, entityOther},
		{scriptedCall{"traverse", "traverse", fmt.Sprintf(`{"entity":%q}`, entityB)}, []string{entityB}, entityOther},
		{scriptedCall{"docs", "list_documents", `{}`}, []string{first, second}, other},
		{scriptedCall{"status", "status", fmt.Sprintf(`{"document_id":%q}`, first)}, []string{first}, other},
		{scriptedCall{"statuses", "status", `{}`}, []string{first, second}, other},
	}
	calls := make([]scriptedCall, 0, len(cases))
	for _, tc := range cases {
		calls = append(calls, tc.call)
	}
	stub := newLLMStub(t, toolCallsReply(calls...), contentReply("Both sources report the same finding."))
	s := NewServer(enabledCfg(stub.srv.URL), f.Store, nil)
	resp, err := s.Ask(t.Context(), AskRequest{Question: "What do the sources say?", Domain: f.Parent})
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.Evidence) != len(cases) {
		t.Fatalf("ask response = %+v", resp)
	}
	for i, tc := range cases {
		result := string(resp.Evidence[i].Result)
		if tc.call.name == "get_chunks" {
			var read chunkread.Result
			if err := json.Unmarshal(resp.Evidence[i].Result, &read); err != nil {
				t.Fatalf("decode get_chunks evidence: %v", err)
			}
			if len(read.Chunks) != 2 || read.Chunks[0].ID != tc.want[0] || read.Chunks[1].ID != tc.want[1] {
				t.Errorf("get_chunks did not return both passages: %s", result)
			}
			continue
		}
		for _, want := range tc.want {
			if !strings.Contains(result, want) {
				t.Errorf("%s did not return %s: %s", tc.call.id, want, result)
			}
		}
		if strings.Contains(result, tc.exclude) {
			t.Errorf("%s returned outside result %s: %s", tc.call.id, tc.exclude, result)
		}
	}
}

func TestStructuredAnswerIncludesSubdomainPassages(t *testing.T) {
	f := graphtest.DomainScope(t)
	f.Link()
	// Two different parts (distinct sources, so lineage never retires one for
	// the other) that share one parsed base in sibling subdomains.
	const base = "fixtures/acme-catalogue"
	domains := []string{f.First, f.Second}
	sources := []string{base + "-p001-008", base + "-p009-016"}
	docIDs, chunkIDs := make([]string, len(domains)), make([]string, len(domains))
	for i, domain := range domains {
		doc, err := f.Store.UpsertDocument(t.Context(), graph.DocumentInput{
			Kind: "file", Source: sources[i], Hash: f.Word + domain, Domain: domain,
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := f.Store.DeleteDocument(context.Background(), doc.ID); err != nil {
				t.Error(err)
			}
		})
		if err := f.Store.PutChunks(t.Context(), doc.ID, []graph.Chunk{{Text: "Catalogue excerpt"}}); err != nil {
			t.Fatal(err)
		}
		docIDs[i], chunkIDs[i] = doc.ID, doc.ID+"-c0"
	}
	stub := newLLMStub(t,
		toolCallReply("read", "get_chunks", fmt.Sprintf(`{"ids":[%q,%q],"with_products":false}`, chunkIDs[0], chunkIDs[1])),
		contentReply(fmt.Sprintf("See [[%s]] and [[%s]].", chunkIDs[0], chunkIDs[1])),
	)
	cfg := enabledCfg(stub.srv.URL)
	cfg.Agent.AnswerEnabled = true
	s := NewServer(cfg, f.Store, nil)
	rr := postResponse(s, fmt.Sprintf(`{"input":"What do the sources say?","domain":%q,"store":false,"include":["passages","sources"]}`, f.Parent))
	expectAnswerHTTP(t, rr, http.StatusOK, "", "")

	var resp responseResult
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Domain != f.Parent || len(resp.Passages) != 2 || len(resp.Sources) != 2 {
		t.Fatalf("structured answer = %s", rr.Body)
	}
	scope, err := f.Store.ResolveScope(t.Context(), f.Parent)
	if err != nil {
		t.Fatal(err)
	}
	hydrated, err := f.Store.ChunkDocuments(t.Context(), scope, chunkIDs)
	if err != nil {
		t.Fatal(err)
	}
	for i, domain := range domains {
		p := resp.Passages[i]
		if p.ChunkID != chunkIDs[i] || p.DocumentID != docIDs[i] || p.Source != sources[i] {
			t.Errorf("passage %d = %+v, want citation from %s", i, p, domain)
		}
		if doc := hydrated[p.ChunkID]; doc.Domain != domain || doc.SourceKind != "file" {
			t.Errorf("hydrated document = %+v, want a file from %s", doc, domain)
		}
		wantKey := "part:" + strconv.Quote(domain) + `:"fixtures/acme-catalogue":""`
		if p.Part == nil || p.Part.SourceKey != wantKey || resp.Sources[i].Key != wantKey ||
			len(resp.Sources[i].Documents) != 1 || resp.Sources[i].Documents[0].DocumentID != docIDs[i] {
			t.Errorf("passage part = %+v, source = %+v, want %s for %s", p.Part, resp.Sources[i], wantKey, docIDs[i])
		}
	}
}

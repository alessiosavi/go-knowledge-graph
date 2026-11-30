package agent

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/alessiosavi/go-knowledge-graph/internal/graph"
	"github.com/alessiosavi/go-knowledge-graph/internal/graph/graphtest"
)

func TestAgentTypedReadsHierarchy(t *testing.T) {
	f := graphtest.DomainScope(t)
	f.Link()
	first, second, other := f.Documents[f.First], f.Documents[f.Second], f.Documents[f.Other]
	entityA := graph.EntityID(graph.DomainKey(f.First, f.Word))
	entityB := graph.EntityID(graph.DomainKey(f.Second, f.Word))
	entityOther := graph.EntityID(graph.DomainKey(f.Other, f.Word))
	cases := []struct {
		call    scriptedCall
		want    []string
		exclude string
	}{
		{scriptedCall{"search", "search", fmt.Sprintf(`{"query":%q,"kind":"chunk"}`, f.Word)}, []string{first, second}, other},
		{scriptedCall{"chunks", "get_chunks", fmt.Sprintf(`{"ids":[%q,%q],"with_products":false}`, first+"-c0", second+"-c0")}, []string{first, second}, other},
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
	stub := newLLMStub(t, toolCallsReply(calls...), contentReply(fmt.Sprintf("See %s-c0 and %s-c0.", first, second)))
	s := NewServer(enabledCfg(stub.srv.URL), f.Store, nil)
	resp, err := s.Ask(t.Context(), AskRequest{Question: "What do the sources say?", Domain: f.Parent})
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.Evidence) != len(cases) || !strings.Contains(resp.Answer, first+"-c0") || !strings.Contains(resp.Answer, second+"-c0") {
		t.Fatalf("ask response = %+v", resp)
	}
	for i, tc := range cases {
		result := string(resp.Evidence[i].Result)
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
	first, second := f.Documents[f.First]+"-c0", f.Documents[f.Second]+"-c0"
	stub := newLLMStub(t,
		toolCallReply("read", "get_chunks", fmt.Sprintf(`{"ids":[%q,%q],"with_products":false}`, first, second)),
		contentReply(fmt.Sprintf("See [[%s]] and [[%s]].", first, second)),
	)
	cfg := enabledCfg(stub.srv.URL)
	cfg.Agent.AnswerEnabled = true
	s := NewServer(cfg, f.Store, nil)
	rr := postAnswer(t, s, fmt.Sprintf(`{"question":"What do the sources say?","domain":%q}`, f.Parent))
	expectAnswerHTTP(t, rr, http.StatusOK, "", "")

	var resp AnswerResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Domain != f.Parent || len(resp.Passages) != 2 {
		t.Fatalf("structured answer = %s", rr.Body)
	}
	for i, domain := range []string{f.First, f.Second} {
		p := resp.Passages[i]
		id := f.Documents[domain]
		if p.ChunkID != id+"-c0" || p.DocumentID != id || p.Source != domain {
			t.Errorf("passage %d = %+v, want citation from %s", i, p, domain)
		}
	}
}

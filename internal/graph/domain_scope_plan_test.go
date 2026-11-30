package graph_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/alessiosavi/go-knowledge-graph/internal/graph"
	"github.com/alessiosavi/go-knowledge-graph/internal/graph/graphtest"
)

func TestDocumentsScopeUsesDomainIndex(t *testing.T) {
	f := graphtest.DomainScope(t)
	f.Link()
	ctx := t.Context()
	scope, err := f.Store.ResolveScope(ctx, f.Parent)
	if err != nil {
		t.Fatal(err)
	}
	calls := graph.CaptureReadQueries(f.Store, func() {
		if _, err := f.Store.DocumentsInWindow(ctx, graph.StatusReceived, scope, 100, graph.DateWindow{}); err != nil {
			t.Fatal(err)
		}
	})
	if len(calls) != 1 || !strings.Contains(calls[0].Query, "d.domain IN $domains") {
		t.Fatalf("expected one parameterized membership read, got %v", calls)
	}
	plan, err := f.Store.RunReadQuery(ctx, "EXPLAIN "+calls[0].Query, calls[0].Params, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range plan.Rows {
		if line, _ := row["QUERY PLAN"].(string); strings.Contains(line, "ScanAllByLabelProperties") && strings.Contains(line, "Document") && strings.Contains(line, "domain") {
			t.Logf("documents scope index: %s", line)
			return
		}
	}
	t.Fatalf("documents scope plan = %v, want a domain index lookup", plan.Rows)
}

func TestResolveScope(t *testing.T) {
	f := graphtest.DomainScope(t)
	f.Link()
	for _, tc := range []struct {
		slug    string
		members []string
	}{
		{f.Parent, []string{f.First, f.Second, f.Parent}},
		{f.First, []string{f.First}},
		{f.Other, []string{f.Other}},
		{f.Empty, []string{f.Empty}},
		{f.Unknown, []string{f.Unknown}},
		{"", nil},
	} {
		scope, err := f.Store.ResolveScope(t.Context(), tc.slug)
		if err != nil || scope.Root != tc.slug || !slices.Equal(scope.Domains, tc.members) ||
			(scope.Domains == nil) != (tc.members == nil) || scope.All() != (tc.slug == "") {
			t.Errorf("ResolveScope(%q) = %+v, %v, want %v", tc.slug, scope, err, tc.members)
		}
	}
}

package graph_test

import (
	"errors"
	"testing"

	"github.com/alessiosavi/go-knowledge-graph/internal/graph"
	"github.com/alessiosavi/go-knowledge-graph/internal/graph/graphtest"
)

func TestEntitySelectorsUnderDomainHierarchy(t *testing.T) {
	f := graphtest.DomainScope(t)
	f.Link()
	slugs := []string{f.Parent, f.First, f.Second}
	scopes := make(map[string]graph.Scope, len(slugs))
	for _, slug := range slugs {
		scope, err := f.Store.ResolveScope(t.Context(), slug)
		if err != nil {
			t.Fatal(err)
		}
		scopes[slug] = scope
	}
	for _, child := range []string{f.First, f.Second} {
		key := graph.DomainKey(child, f.Word)
		id := graph.EntityID(key)
		retiredID, retiredKey := id+"-retired", key+"-retired"
		graphtest.SeedMergedEntity(t, retiredID, retiredKey, id)
		for _, selector := range []string{id, key, retiredID, retiredKey} {
			t.Run(selector, func(t *testing.T) {
				for _, slug := range slugs {
					opt := graph.ViewOptions{Scope: scopes[slug]}
					view, viewErr := f.Store.EntityViewOpts(t.Context(), selector, opt)
					sub, traverseErr := f.Store.TraverseOpts(t.Context(), selector, "", "out", 1, 10, opt)
					if slug != f.Parent && slug != child {
						if !errors.Is(viewErr, graph.ErrNotFound) || !errors.Is(traverseErr, graph.ErrNotFound) {
							t.Errorf("sibling scope %q: view error %v, traversal error %v", slug, viewErr, traverseErr)
						}
						continue
					}
					if viewErr != nil || view.ID != id || view.Domain != child ||
						traverseErr != nil || len(sub.Nodes) < 1 || sub.Nodes[0].ID != id || sub.Nodes[0].Domain != child {
						t.Errorf("scope %q: view %+v (%v), traversal %+v (%v), want %q in %q",
							slug, view.EntityRef, viewErr, sub.Nodes, traverseErr, id, child)
					}
					if selector == retiredID || selector == retiredKey {
						if view.Requested != selector || view.ResolvedVia != "merged" ||
							sub.Requested != selector || sub.ResolvedVia != "merged" {
							t.Errorf("scope %q: merge provenance = %q/%q and %q/%q",
								slug, view.Requested, view.ResolvedVia, sub.Requested, sub.ResolvedVia)
						}
					}
				}
			})
		}
	}
}

func TestChunkDocumentsUnderDomainHierarchy(t *testing.T) {
	f := graphtest.DomainScope(t)
	f.Link()
	slugs := []string{f.First, f.Second, f.Parent, f.Other}
	ids := make([]string, 0, len(slugs))
	for _, slug := range slugs {
		ids = append(ids, f.Documents[slug]+"-c0")
	}
	for _, tc := range []struct {
		slug string
		want []string
	}{
		{f.Parent, slugs[:3]},
		{f.First, slugs[:1]},
		{"", nil}, // legacy: an empty root hydrates only documents without a domain
	} {
		scope, err := f.Store.ResolveScope(t.Context(), tc.slug)
		if err != nil {
			t.Fatal(err)
		}
		got, err := f.Store.ChunkDocuments(t.Context(), scope, ids)
		if err != nil || len(got) != len(tc.want) {
			t.Errorf("scope %q: documents %+v (%v), want %v", tc.slug, got, err, tc.want)
		}
		for _, slug := range tc.want {
			id := f.Documents[slug]
			if got[id+"-c0"].DocumentID != id {
				t.Errorf("scope %q: missing document %s", tc.slug, id)
			}
		}
	}
}

package graphtest

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/alessiosavi/go-knowledge-graph/internal/graph"
)

// DomainScopeFixture seeds distinct documents and matching chunks and entities
// in a parent, two children and an unrelated domain. Link installs PART_OF.
type DomainScopeFixture struct {
	Store                               *graph.Store
	Parent, First, Second, Other, Empty string
	Unknown, Word                       string
	Documents                           map[string]string
	Link                                func()
}

func DomainScope(t *testing.T) DomainScopeFixture {
	t.Helper()
	st := Store(t)
	run := lookupFixtureQuery(t)
	tag := fmt.Sprintf("scope%d", time.Now().UnixNano())
	f := DomainScopeFixture{
		Store: st, Parent: tag + "-parent", First: tag + "-a", Second: tag + "-b",
		Other: tag + "-other", Empty: tag + "-empty", Unknown: tag + "-unknown", Word: tag,
		Documents: make(map[string]string),
	}
	slugs := map[string]any{"ids": []string{f.Parent, f.First, f.Second, f.Other, f.Empty}}
	run(`UNWIND $ids AS id CREATE (:Domain {id:id})`, slugs)
	t.Cleanup(func() { run(`MATCH (d:Domain) WHERE d.id IN $ids DETACH DELETE d`, slugs) })
	f.Link = func() {
		t.Helper()
		// Link through the supported admin writer, not raw Cypher.
		for _, child := range []string{f.Second, f.First} {
			if _, err := st.SetDomainParent(t.Context(), child, f.Parent); err != nil {
				t.Fatal(err)
			}
		}
	}
	ctx := t.Context()
	for i, slug := range []string{f.Parent, f.First, f.Second, f.Other} {
		doc, err := st.UpsertDocument(ctx, graph.DocumentInput{
			Kind: "text", Source: slug, Hash: tag, Domain: slug,
		})
		if err != nil {
			t.Fatal(err)
		}
		f.Documents[slug] = doc.ID
		t.Cleanup(func() {
			if err := st.DeleteDocument(context.Background(), doc.ID); err != nil {
				t.Error(err)
			}
		})
		if err := st.PutChunks(ctx, doc.ID, []graph.Chunk{{Text: fmt.Sprintf("%s passage %d", tag, i)}}); err != nil {
			t.Fatal(err)
		}
		entity := graph.EntityUpsert{Key: graph.DomainKey(slug, tag), Name: tag}
		if err := st.UpsertExtractionOpts(ctx, doc.ID, doc.ID+"-c0", "mock", []graph.EntityUpsert{entity}, nil, graph.WriteOptions{Domain: slug}); err != nil {
			t.Fatal(err)
		}
	}
	return f
}

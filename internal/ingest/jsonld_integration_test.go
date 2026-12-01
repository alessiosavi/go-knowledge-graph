package ingest_test

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/alessiosavi/go-knowledge-graph/internal/chunkread"
	"github.com/alessiosavi/go-knowledge-graph/internal/graph"
	"github.com/alessiosavi/go-knowledge-graph/internal/ingest"
	"github.com/alessiosavi/go-knowledge-graph/internal/search"
)

func TestJSONLDAcmeSearchAndCitation(t *testing.T) {
	env := newPipelineEnv(t) // Skips without GKG_TEST_MEMGRAPH_URI.
	ctx := t.Context()
	body, err := os.ReadFile("testdata/acme-product.html")
	if err != nil {
		t.Fatal(err)
	}
	source := fmt.Sprintf("https://acme.example/products/kettle?fixture=%d", time.Now().UnixNano())
	env.cfg.Ingest.ChunkDedup = "off"
	env.p = ingest.NewPipeline(env.cfg, env.st, env.mock, env.ix, ingest.DefaultLoader(nil, nil))
	// Citations resolve within a domain, so the document needs one.
	env.p.SetWriteMode(ingest.WriteMode{Domains: true})
	res, err := env.p.Submit(ctx, ingest.Input{Kind: "file", Source: source, Bytes: body})
	if err != nil || res.Noop {
		t.Fatalf("submit: %+v, %v", res, err)
	}
	t.Cleanup(func() {
		if err := env.st.DeleteDocument(context.Background(), res.DocumentID); err != nil {
			t.Error(err)
		}
	})
	if err := env.p.Process(ctx, res.DocumentID); err != nil {
		t.Fatal(err)
	}

	const gtin = "0012345678905"
	hits, err := search.Query(ctx, env.st, nil, gtin, "chunk", 20)
	if err != nil {
		t.Fatal(err)
	}
	for _, hit := range hits {
		if hit.DocID != res.DocumentID {
			continue
		}
		read, err := chunkread.Read(ctx, env.st, chunkread.Request{IDs: []string{hit.ID}})
		if err != nil || len(read.Chunks) != 1 {
			t.Fatalf("chunk read: %+v, %v", read, err)
		}
		c := read.Chunks[0]
		if c.Truncated || !strings.Contains(c.Text, `"gtin13": "`+gtin+`"`) {
			t.Fatalf("chunk did not return the exact GTIN: %+v", c)
		}
		doc, err := env.st.Document(ctx, c.DocID)
		if err != nil || doc.Status != graph.StatusDone {
			t.Fatalf("owning document must be done: %+v, %v", doc, err)
		}
		citations, err := env.st.ChunkDocuments(ctx, graph.Exact(doc.Domain), []string{c.ID})
		citation := citations[c.ID]
		if err != nil || citation.DocumentID != res.DocumentID || citation.Source != source {
			t.Fatalf("GTIN chunk citation must resolve to %q: %+v, %v", source, citation, err)
		}
		return
	}
	t.Fatalf("GTIN search did not return the ingested file: %+v", hits)
}

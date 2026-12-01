package ingest

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/alessiosavi/go-knowledge-graph/internal/config"
	"github.com/alessiosavi/go-knowledge-graph/internal/dedup"
	"github.com/alessiosavi/go-knowledge-graph/internal/extract"
	"github.com/alessiosavi/go-knowledge-graph/internal/graph"
)

func TestJSONLDKeepsDistinctChunkFacts(t *testing.T) {
	const description = "This stainless steel kettle has a removable limescale filter, a resilient hinge on the lid, a water level indicator, and an ergonomic handle shaped for comfortable pouring. The wide opening makes cleaning straightforward. The non-slip base keeps the kettle stable on the counter, while the insulated grip stays cool to the touch. The brushed finish resists fingerprints and is easy to wipe clean. The generous capacity works well for families and guests. The automatic shutoff makes everyday tea preparation simple. A cord storage compartment under the base keeps the counter tidy. The box includes a multilingual manual and a quick start guide."
	for _, tc := range []struct {
		mode, sku, price string
	}{
		{"near", "AK-2", "49.95"},
		{"exact", "AK-2", "49.90"},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			script := fmt.Sprintf(`[
				{"@type":"Product","name":"Acme kettle","sku":"AK-1","description":%q,"price":49.90},
				{"@type":"Product","name":"Acme kettle","sku":%q,"description":%q,"price":%s}
			]`, description, tc.sku, description, tc.price)
			p, store := spoolPipeline(t)
			p.cfg.Ingest.ChunkDedup = tc.mode
			p.cfg.Ingest.JaccardThreshold = 0.85
			p.store = jsonLDChunkStore{spoolStore: store}
			p.load = DefaultLoader(nil, nil)
			extractor := &jsonLDExtractRecorder{}
			p.prov = extractor
			body := "<html><body><p>Visible article.</p>" + jsonLDScript(script) + "</body></html>"
			res := submitSpool(t, p, Input{Kind: "file", Source: "page.html", Bytes: []byte(body)})
			if err := p.Process(t.Context(), res.DocumentID); err != nil {
				t.Fatal(err)
			}
			chunks := store.chunks[res.DocumentID]
			if len(chunks) != 3 || store.docs[res.DocumentID].Status != graph.StatusDone {
				t.Fatalf("want a finished document with article and two products, got %d chunks, status=%s",
					len(chunks), store.docs[res.DocumentID].Status)
			}
			if chunks[2].DuplicateOf != "" || chunks[1].ExactKey == chunks[2].ExactKey {
				t.Fatalf("distinct SKU/price marked duplicate: %q, duplicate_of=%q", chunks[2].Text, chunks[2].DuplicateOf)
			}
			if len(extractor.chunks) != 3 || !strings.Contains(extractor.chunks[1].Text, `"sku": "AK-1"`) ||
				!strings.Contains(extractor.chunks[2].Text, fmt.Sprintf(`"sku": %q`, tc.sku)) ||
				!strings.Contains(extractor.chunks[2].Text, `"price": `+tc.price) {
				t.Fatal("second SKU and price did not reach extraction")
			}
		})
	}
}

type jsonLDExtractRecorder struct {
	extract.Mock
	chunks []extract.RequestChunk
}

func (p *jsonLDExtractRecorder) Extract(ctx context.Context, req extract.Request) ([]extract.ChunkResult, error) {
	p.chunks = append(p.chunks, req.Chunks...)
	return p.Mock.Extract(ctx, req)
}

func TestJSONLDStructuredContinuationsMatchIdenticalSections(t *testing.T) {
	firstLine := "## Structured data: Organization\n" + `"name": "` + strings.Repeat("x", 3440) + `"`
	const body = `"description": "The Acme group publishes terms and policies for all customers and suppliers"`
	store := jsonLDChunkStore{chunks: make(map[string]graph.Chunk)}
	p := &Pipeline{
		cfg: config.Config{Ingest: config.IngestConfig{
			ChunkWords: 4, ChunkDedup: "near", JaccardThreshold: 0.85,
		}},
		store: store,
		ix:    dedup.New(),
	}
	structured := firstLine + "\n" + body
	text := "Article mentions ## Structured data inline.\n\n" + body + "\n\n" + structured
	chunks, err := p.buildChunks(t.Context(), &graph.Document{ID: "first"}, Loaded{Text: text, StructuredBytes: len(structured)})
	if err != nil || len(chunks) != 4 {
		t.Fatalf("want two article chunks, heading and continuation, got %+v, err=%v", chunks, err)
	}
	for i, c := range chunks {
		if i >= 2 && (c.ExactKey == "" || len(c.MinhashSig) != 0 || len(c.BandKeys) != 0 || c.DuplicateOf != "") {
			t.Errorf("want a raw exact key and no near match for %q, got %+v", c.Text, c)
		}
		if i == 1 && len(c.MinhashSig) == 0 {
			t.Errorf("inline heading marker changed article matching for %q", c.Text)
		}
		c.DocID, c.ID = "first", graph.ChunkID("first", c.Seq)
		store.chunks[c.ID] = c
		p.index(c.ID, chunkFP(c))
	}
	if gets := p.ix.Lookup(chunkFP(chunks[1])); !slices.Equal(gets, []string{graph.ChunkID("first", 1)}) {
		t.Errorf("near candidates for article text = %v", gets)
	}

	// A continuation matches across pages when its whole section is identical.
	for _, tc := range []struct {
		body      string
		identical bool
	}{
		{body, true},
		{strings.TrimSuffix(body, `"`) + `!"`, false},
	} {
		text := firstLine + "\n" + tc.body + "\n\n## Structured data\n" + `"name": "Other"`
		another, err := p.buildChunks(t.Context(), &graph.Document{ID: "second"}, Loaded{Text: text, StructuredBytes: len(text)})
		if err != nil || len(another) != 3 {
			t.Fatalf("want first section with heading and continuation, then a second section, got %+v, err=%v", another, err)
		}
		for i := range 2 {
			want := ""
			if tc.identical {
				want = graph.ChunkID("first", i+2)
			}
			if another[i].DuplicateOf != want {
				t.Errorf("chunk %d duplicate of %q, want %q", i, another[i].DuplicateOf, want)
			}
		}
		if another[1].Text != tc.body {
			t.Errorf("continuation = %q, want %q", another[1].Text, tc.body)
		}
	}
}

type jsonLDChunkStore struct {
	*spoolStore
	chunks map[string]graph.Chunk
}

func (jsonLDChunkStore) SameIdentityDocumentIDs(context.Context, string, string) (map[string]bool, error) {
	return nil, nil
}

func (s jsonLDChunkStore) ChunkRefsByExactKey(_ context.Context, key string, exclude []string, self string) ([]graph.ChunkRef, error) {
	var refs []graph.ChunkRef
	for _, c := range s.chunks {
		if c.ExactKey == key && c.ID != self && !slices.Contains(exclude, c.DocID) {
			refs = append(refs, graph.ChunkRef{ID: c.ID, DocID: c.DocID})
		}
	}
	return refs, nil
}

func (s jsonLDChunkStore) ChunkByID(_ context.Context, id string) (graph.Chunk, error) {
	if c, ok := s.chunks[id]; ok {
		return c, nil
	}
	return graph.Chunk{}, graph.ErrNotFound
}

func TestJSONLDRecoveryPreservesExactOnlyChunk(t *testing.T) {
	p, store := spoolPipeline(t)
	const id = "exact-only-document"
	c := graph.Chunk{ID: graph.ChunkID(id, 0), Text: "## Structured data: Product\n- name: Stainless steel electric Acme kettle"}
	c.ExactKey = "jsonld:" + sha256Hex(c.Text)
	store.docs[id] = graph.Document{ID: id, Status: graph.StatusChunked}
	store.chunks[id] = []graph.Chunk{c}
	p.store = jsonLDChunkStore{spoolStore: store}
	p.ix = dedup.New()
	stop := errors.New("stop after fingerprint recovery")
	p.prov = &spoolProvider{err: stop}
	if err := p.Process(t.Context(), id); !errors.Is(err, stop) {
		t.Fatalf("want extraction to start without re-fingerprinting the chunk, got %v", err)
	}
}

func (jsonLDChunkStore) PutFingerprint(context.Context, string, dedup.FP) error {
	return errors.New("unexpected fingerprint write for an exact-only chunk")
}

func TestJSONLDKeepsFAQAssociation(t *testing.T) {
	const question = "How should I maintain the kettle I bought for regular use, taking particular care to avoid leaving water in it for long periods and keeping the finish clean while following the manufacturer's detailed recommendations before the next use?"
	const answer = "No, return it to the retailer."
	visible := "<p>" + question + " Refer to your user manual. Can I repair a faulty switch? " + answer + "</p>"
	script := fmt.Sprintf(`{"@type":"FAQPage","mainEntity":{"@type":"Question","name":%q,"acceptedAnswer":{"text":%q}}}`, question, answer)
	got, err := Decode([]byte("<html><body>"+visible+jsonLDScript(script)+"</body></html>"), "text/html", nil)
	want := fmt.Sprintf(`"mainEntity": {"@type":"Question","name":%q,"acceptedAnswer":{"text":%q}}`, question, answer)
	if err != nil || !strings.HasSuffix(got.Text, want) {
		t.Fatalf("missing question and answer association: %q, %v", got.Text, err)
	}
}

func TestJSONLDReadsScriptsInDocumentOrder(t *testing.T) {
	scripts := "<!--" + jsonLDScript(`{"name":"commented"}`) + "-->" +
		"<svg><script /></svg><template>" + jsonLDScript(`{"name":"in template"}`) + "</template>" +
		jsonLDScript(`{"name":"after template"}`)
	got := decodeJSONLDPage(t, scripts).Text
	want := "Visible article.\n\n## Structured data\n" + `"name": "in template"` + "\n\n## Structured data\n" + `"name": "after template"`
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestJSONLDDeepHTMLKeepsClosedScriptAndVisibleText(t *testing.T) {
	scripts := jsonLDScript(`{"name":"before deeply nested HTML"}`) + strings.Repeat("<div>", 600)
	want := "Visible article.\n\n## Structured data\n" + `"name": "before deeply nested HTML"`
	if got := decodeJSONLDPage(t, scripts).Text; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestJSONLDPartialClosingTag(t *testing.T) {
	body := `<html><body><p>Visible article.</p><script type="application/ld+json">{"name":"partial close"}</script `
	loaded, err := Decode([]byte(body), "text/html", nil)
	if err != nil || loaded.Text != "Visible article." {
		t.Fatalf("want only visible text, got %q, err=%v", loaded.Text, err)
	}
}

func TestJSONLDOmitsHeadingWithoutProperties(t *testing.T) {
	script := `[{"image":"image.png","@context":"https://schema.org"},{"logo":"logo.svg"},{"@type":"Product","sku":"AK-1"}]`
	want := "## Structured data: Product\n" + `"@type": "Product"` + "\n" + `"sku": "AK-1"`
	if got := structuredData([]byte(jsonLDScript(script))); got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

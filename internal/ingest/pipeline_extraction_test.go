package ingest

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/alessiosavi/go-knowledge-graph/internal/config"
	"github.com/alessiosavi/go-knowledge-graph/internal/extract"
	"github.com/alessiosavi/go-knowledge-graph/internal/graph"
	"github.com/alessiosavi/go-knowledge-graph/internal/obs"
)

func TestBuildExtractionNameIdentity(t *testing.T) {
	p := &Pipeline{cfg: config.Config{}}
	r := extract.ChunkResult{
		Mentions: []extract.Mention{
			{Label: "product", Text: "`Widget`", Score: 0.4},
			{Label: "organization", Text: "Widget’s", Score: 0.9},
			{Label: "technology", Text: "**Widget**", Score: 0.8},
			{Label: "work", Text: "Note"},
		},
		Candidates: []extract.Candidate{{Label: "uses", Head: 1, Tail: 3, Score: 0.8}},
	}
	ents, facts, audits := p.buildExtraction(&graph.Document{ID: "doc"}, graph.Chunk{ID: "chunk"}, rawExtraction(r), "test", nil)
	if len(ents) != 2 {
		t.Fatalf("entities = %+v, want two names regardless of type", ents)
	}
	for _, e := range ents {
		if e.Key == "widget" && (e.Name != "Widget" || e.Type != "organization") {
			t.Errorf("entity = %+v, want cleaned name and best-scoring mention type", e)
		}
	}
	if len(facts) != 1 || facts[0].HeadKey != "widget" || facts[0].TailKey != "note" {
		t.Errorf("facts = %+v, want widget -[uses]-> note", facts)
	}
	if len(audits) != 0 {
		t.Errorf("audits = %+v, want none", audits)
	}
}

func TestBuildExtractionDisplayName(t *testing.T) {
	p := &Pipeline{}
	const text = "(Mira Zorbin)"
	r := extract.ChunkResult{Mentions: []extract.Mention{{Label: "person", Text: text, End: len(text)}}}
	ents, _, _ := p.buildExtraction(&graph.Document{ID: "doc"}, graph.Chunk{ID: "chunk"}, rawExtraction(r), "test", nil)
	if len(ents) != 1 || ents[0].Name != "Mira Zorbin" || ents[0].Key != "mira zorbin" {
		t.Fatalf("entities = %+v, want upsert for Mira Zorbin with key mira zorbin", ents)
	}
}

func TestBuildExtractionSameSpanTwoLabels(t *testing.T) {
	for _, scores := range [][2]float64{{0.6, 0.8}, {0.8, 0.8}} {
		for _, reverse := range []bool{false, true} {
			mentions := []extract.Mention{
				{Label: "product", Text: "Shopify", Start: 0, End: 7, Score: scores[0]},
				{Label: "organization", Text: "Shopify", Start: 0, End: 7, Score: scores[1]},
			}
			if reverse {
				slices.Reverse(mentions)
			}
			p := &Pipeline{cfg: config.Config{}}
			ents, _, _ := p.buildExtraction(&graph.Document{ID: "doc"}, graph.Chunk{ID: "chunk"},
				rawExtraction(extract.ChunkResult{Mentions: mentions}), "test", nil)
			want := []graph.MentionSpan{{Start: 0, End: 7, Type: "organization"}}
			if len(ents) != 1 || ents[0].Key != "shopify" || ents[0].Type != "organization" || !slices.Equal(ents[0].Mentions, want) {
				t.Errorf("scores %v, reverse %v: entities = %+v, want shopify with mentions %+v", scores, reverse, ents, want)
			}
		}
	}
}

const ambiguousRelationText = "Dravin coat by Kelmora Atelier in Veylo."

func ambiguousRelationFixture(chunkID string) extract.ChunkResult {
	return extract.ChunkResult{
		ChunkID: chunkID,
		Mentions: []extract.Mention{
			{Label: "product", Text: "Dravin coat", Start: 0, End: 11, Score: 0.9},
			{Label: "organization", Text: "Kelmora Atelier", Start: 15, End: 30, Score: 0.7},
			{Label: "brand", Text: "Kelmora Atelier", Start: 15, End: 30, Score: 0.9},
			{Label: "size", Text: "Veylo", Start: 34, End: 39, Score: 0.8},
			{Label: "material", Text: "Veylo", Start: 34, End: 39, Score: 0.7},
		},
		Diagnostics: []extract.Diagnostic{
			{Type: "ambiguous_relation", Label: "made_by", HeadCandidates: []int{0}, TailCandidates: []int{1, 2}, Score: 0.85},
			{Type: "ambiguous_relation", Label: "has_attribute", HeadCandidates: []int{0}, TailCandidates: []int{3, 4}, Score: 0.9},
		},
	}
}

type ambiguousRelationProvider struct{ extract.Mock }

func (*ambiguousRelationProvider) Extract(_ context.Context, req extract.Request) ([]extract.ChunkResult, error) {
	results := make([]extract.ChunkResult, 0, len(req.Chunks))
	for _, c := range req.Chunks {
		if c.Text != ambiguousRelationText {
			return nil, fmt.Errorf("unexpected chunk text %q", c.Text)
		}
		results = append(results, ambiguousRelationFixture(c.ID))
	}
	return results, nil
}

type ambiguousRelationStore struct {
	*spoolStore
	facts []graph.FactUpsert
}

func (s *ambiguousRelationStore) UpsertExtractionOpts(_ context.Context, _, _, _ string, _ []graph.EntityUpsert, facts []graph.FactUpsert, _ graph.WriteOptions) error {
	s.facts = append(s.facts, facts...)
	return nil
}

func (*ambiguousRelationStore) SetDocumentHygiene(context.Context, string, map[string]int) error {
	return nil
}

func TestPipelineAmbiguousRelationDiagnostics(t *testing.T) {
	const preset = `entities:
  - name: product
  - name: organization
  - name: brand
  - name: size
    scope: document
  - name: material
relations:
  - name: made_by
  - name: has_attribute
`
	for _, hygiene := range []bool{false, true} {
		t.Run(fmt.Sprintf("hygiene=%t", hygiene), func(t *testing.T) {
			p, spool := spoolPipeline(t)
			store := &ambiguousRelationStore{spoolStore: spool}
			p.store = store
			p.prov = &ambiguousRelationProvider{}
			p.SetWriteMode(WriteMode{Hygiene: hygiene})
			p.cfg.Labels.PresetsDir = t.TempDir()
			if err := os.WriteFile(filepath.Join(p.cfg.Labels.PresetsDir, "catalogue.yaml"), []byte(preset), 0o600); err != nil {
				t.Fatal(err)
			}
			metrics := obs.New()
			p.SetMetrics(metrics)
			res := submitSpool(t, p, Input{Kind: "text", Source: "catalogue", Text: ambiguousRelationText, Labels: "catalogue"})
			if err := p.Process(t.Context(), res.DocumentID); err != nil {
				t.Fatal(err)
			}
			if len(store.facts) != 1 || store.facts[0].Rel != "made_by" || store.facts[0].HeadKey != "dravin coat" || store.facts[0].TailKey != "kelmora atelier" {
				t.Errorf("stored facts = %+v, want only Dravin coat -[made_by]-> Kelmora Atelier", store.facts)
			}
			scrape := httptest.NewRecorder()
			metrics.Handler().ServeHTTP(scrape, httptest.NewRequest(http.MethodGet, "/metrics", nil))
			for _, want := range []string{`gkg_ambiguous_relations_total{outcome="bound"} 1`, `gkg_ambiguous_relations_total{outcome="withheld"} 1`} {
				if !strings.Contains(scrape.Body.String(), want+"\n") {
					t.Errorf("missing metric %q", want)
				}
			}
		})
	}
}

func TestBuildExtractionKeepsDistinctSpans(t *testing.T) {
	p := &Pipeline{cfg: config.Config{}}
	ents, _, _ := p.buildExtraction(&graph.Document{ID: "doc"}, graph.Chunk{ID: "chunk"}, rawExtraction(extract.ChunkResult{
		Mentions: []extract.Mention{
			{Label: "technology", Text: "Widget", Start: 0, End: 6, Score: 0.8},
			{Label: "product", Text: "Widget", Start: 12, End: 18, Score: 0.8},
			{Label: "organization", Text: "Widget", Start: 12, End: 18, Score: 0.6},
		},
	}), "test", nil)
	want := []graph.MentionSpan{{Start: 0, End: 6, Type: "technology"}, {Start: 12, End: 18, Type: "product"}}
	if len(ents) != 1 || ents[0].Type != "product" || !slices.Equal(ents[0].Mentions, want) {
		t.Errorf("entities = %+v, want best type product and mentions %+v", ents, want)
	}
}

func TestBuildExtractionSkipsEmptyKeys(t *testing.T) {
	for _, scoped := range []bool{false, true} {
		t.Run(fmt.Sprintf("scoped=%t", scoped), func(t *testing.T) {
			testBuildExtractionSkipsEmptyKeys(t, map[string]bool{"product": scoped})
		})
	}
}

func testBuildExtractionSkipsEmptyKeys(t *testing.T, docScoped map[string]bool) {
	t.Helper()
	p := &Pipeline{cfg: config.Config{}}
	p.cfg.Ingest.StoreFloor = 0.15
	for _, empty := range []string{"", " ", "``", "**", "_", "'s", " ’s ", "...", "`'s`"} {
		t.Run(empty, func(t *testing.T) {
			r := extract.ChunkResult{
				Mentions: []extract.Mention{{Label: "product", Text: empty}, {Label: "work", Text: "Note"}},
				Candidates: []extract.Candidate{
					{Label: "uses", Head: 0, Tail: 1, Score: 0.8},
					{Label: "uses", Head: 1, Tail: 0, Score: 0.8},
					{Label: "uses", Head: 0, Tail: 1, Score: 0.1},
					{Label: "uses", Head: 1, Tail: 0, Score: 0.1},
				},
			}
			ents, facts, audits := p.buildExtraction(&graph.Document{ID: "doc"}, graph.Chunk{ID: "chunk"}, rawExtraction(r), "test", docScoped)
			if len(ents) != 1 || ents[0].Key != "note" {
				t.Errorf("entities = %+v, want only note", ents)
			}
			if len(facts) != 0 || len(audits) != 0 {
				t.Errorf("facts = %+v, audits = %+v, want none for empty endpoints", facts, audits)
			}
		})
	}
}

func TestBuildExtractionDocumentScope(t *testing.T) {
	p := &Pipeline{cfg: config.Config{}}
	p.cfg.Ingest.StoreFloor = 0.15
	r := extract.ChunkResult{
		Mentions: []extract.Mention{
			{Label: "amount", Text: "€500", Start: 0, End: 6, Score: 0.9},
			{Label: "organization", Text: "Shopify", Start: 7, End: 14, Score: 0.9},
		},
		Candidates: []extract.Candidate{
			{Label: "amount_of", Head: 0, Tail: 1, Score: 0.8},
			{Label: "billed", Head: 1, Tail: 0, Score: 0.8},
			{Label: "amount_of", Head: 0, Tail: 1, Score: 0.1},
			{Label: "billed", Head: 1, Tail: 0, Score: 0.1},
		},
	}
	keys := make(map[string]bool)
	for _, docID := range []string{"A", "B"} {
		ents, facts, audits := p.buildExtraction(&graph.Document{ID: docID}, graph.Chunk{ID: docID + "-c0"}, rawExtraction(r), "test", map[string]bool{"amount": true})
		amountKey := graph.ScopedEntityKey(docID, "€500")
		organizationKey := graph.EntityKey("Shopify")
		if len(ents) != 2 {
			t.Fatalf("doc %s: entities = %+v, want two", docID, ents)
		}
		byKey := make(map[string]graph.EntityUpsert)
		for _, ent := range ents {
			byKey[ent.Key] = ent
		}
		if ent, ok := byKey[amountKey]; !ok || ent.Name != "€500" || ent.Type != "amount" || !slices.Equal(ent.Mentions, []graph.MentionSpan{{Start: 0, End: 6, Type: "amount"}}) {
			t.Errorf("doc %s: amount = %+v, want scoped amount with its mention", docID, ent)
		}
		if ent, ok := byKey[organizationKey]; !ok || ent.Name != "Shopify" {
			t.Errorf("doc %s: organization = %+v, want unscoped Shopify", docID, ent)
		}
		if len(facts) != 2 || facts[0].HeadKey != amountKey || facts[0].TailKey != organizationKey || facts[1].HeadKey != organizationKey || facts[1].TailKey != amountKey {
			t.Errorf("doc %s: facts = %+v, want scoped keys on both endpoint positions", docID, facts)
		}
		if len(audits) != 2 || audits[0].HeadKey != amountKey || audits[0].TailKey != organizationKey || audits[1].HeadKey != organizationKey || audits[1].TailKey != amountKey {
			t.Errorf("doc %s: audits = %+v, want scoped keys on both endpoint positions", docID, audits)
		}
		keys[amountKey] = true
	}
	if len(keys) != 2 {
		t.Errorf("amount keys = %v, want distinct document keys", keys)
	}
}

func TestLabelsForRejectsScopedRelation(t *testing.T) {
	p := &Pipeline{cfg: config.Config{}}
	p.cfg.Labels.PresetsDir = t.TempDir()
	preset := "entities:\n  - name: amount\n    scope: document\nrelations:\n  - name: amount_of\n    scope: document\n"
	if err := os.WriteFile(filepath.Join(p.cfg.Labels.PresetsDir, "custom.yaml"), []byte(preset), 0o644); err != nil {
		t.Fatal(err)
	}
	_, _, err := p.labelsFor("custom")
	if err == nil || !strings.Contains(err.Error(), "amount_of") || !strings.Contains(err.Error(), "entity labels") {
		t.Fatalf("labelsFor = %v, want error naming relation amount_of", err)
	}
}

func TestJudgeNameUsesMentionText(t *testing.T) {
	if got := judgeName("€500", "#doc1:€500"); got != "€500" {
		t.Errorf("judgeName = %q, want the mention text", got)
	}
	if got := judgeName("  ", "ada lovelace"); got != "ada lovelace" {
		t.Errorf("judgeName without text = %q, want the key", got)
	}
}

func TestLabelsForRejectsUnknownScope(t *testing.T) {
	for _, section := range []string{"entities", "relations"} {
		t.Run(section, func(t *testing.T) {
			p := &Pipeline{cfg: config.Config{}}
			p.cfg.Labels.PresetsDir = t.TempDir()
			preset := fmt.Sprintf("%s:\n  - name: amount\n    scope: global\n", section)
			if err := os.WriteFile(filepath.Join(p.cfg.Labels.PresetsDir, "custom.yaml"), []byte(preset), 0o644); err != nil {
				t.Fatal(err)
			}
			_, _, err := p.labelsFor("custom")
			if err == nil || !strings.Contains(err.Error(), "custom") || !strings.Contains(err.Error(), "amount") {
				t.Fatalf("labelsFor = %v, want error naming preset custom and label amount", err)
			}
		})
	}
}

func TestBuildExtractionDomainKeys(t *testing.T) {
	for _, domains := range []bool{false, true} {
		t.Run(fmt.Sprintf("domains=%v", domains), func(t *testing.T) {
			p := &Pipeline{writeMode: WriteMode{Domains: domains}}
			r := extract.ChunkResult{Mentions: []extract.Mention{
				{Text: "@@", Label: "organization"}, {Text: "Acme", Label: "organization"}, {Text: "2026", Label: "date"},
			}, Candidates: []extract.Candidate{{Label: "dated", Head: 1, Tail: 2, Score: 0.9}, {Label: "uses", Head: 0, Tail: 1, Score: 0.9}}}
			ents, facts, audits := p.buildExtraction(&graph.Document{ID: "doc", Domain: "a"}, graph.Chunk{ID: "chunk"}, rawExtraction(r), "test", map[string]bool{"date": true})
			key := "acme"
			if domains {
				key = "@a:acme"
			}
			if len(ents) != 2 {
				t.Fatalf("entities=%+v", ents)
			}
			keys := map[string]bool{}
			for _, e := range ents {
				keys[e.Key] = true
			}
			if !keys[key] || !keys["#doc:2026"] {
				t.Errorf("entity keys=%v", keys)
			}
			if len(facts) != 1 || facts[0].HeadKey != key || facts[0].TailKey != "#doc:2026" || len(audits) != 0 {
				t.Errorf("facts=%+v, audits=%+v", facts, audits)
			}
		})
	}
}

package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/alessiosavi/go-knowledge-graph/internal/graph"
	"github.com/alessiosavi/go-knowledge-graph/internal/reteval/evidencefixture"
)

type evidenceTrialStore struct {
	*productSearchToolStore
	*graph.ProductLinkIndex
	records map[string]graph.ProductDetail
	edges   []graph.EvidenceEdge
}

func (s *evidenceTrialStore) GetProductWithMentions(ctx context.Context, lookup graph.ProductLookup) (graph.ProductDetailWithMentions, graph.ProductMentionRead, error) {
	p, ok := s.records[lookup.ID]
	if !ok || p.Domain != lookup.Domain {
		return graph.ProductDetailWithMentions{}, graph.ProductMentionRead{}, graph.ErrNotFound
	}
	return graph.ProductDetailWithMentions{ProductDetail: p}, graph.ProductMentionRead{}, ctx.Err()
}
func (*evidenceTrialStore) EvidenceMode() string { return "graph_two_hop" }
func (s *evidenceTrialStore) SearchEvidence(ctx context.Context, r graph.EvidenceRequest) ([]graph.EvidenceEdge, error) {
	if len(r.Passages) == 0 {
		return nil, nil
	}
	return s.edges, ctx.Err()
}

func trialCatalogue(t *testing.T, rows []evidencefixture.Case) *evidenceTrialStore {
	t.Helper()
	st := &evidenceTrialStore{productSearchToolStore: &productSearchToolStore{}, records: map[string]graph.ProductDetail{}}
	var products []graph.Product
	for _, row := range rows {
		for _, record := range row.Products() {
			p := graph.Product{ID: record.ID, ProductID: "trial.example:" + record.ID, Store: "trial.example", Domain: row.Domain, Title: record.Title, Brand: record.Brand, Category: record.Category}
			products = append(products, p)
			d := graph.ProductDetail{Product: p}
			if record.Value != "" {
				f := answerEvidence("mass", record.Value)
				// Localized visible field names on the simulated catalogue records.
				f.Feature.Name = map[string]string{"it": "pesa", "en": "weigh"}[row.Lang]
				d.Features = []graph.ProductEvidence{f}
			}
			st.records[p.ID] = d
		}
	}
	idx, err := graph.BuildCatalogueDiscovery(t.Context(), products, nil)
	if err != nil {
		t.Fatal(err)
	}
	st.ProductLinkIndex = idx
	return st
}

// Decode the synthetic graph schema from source text, independently of
// the judge. Proximity is an exploration edge without confirmation.
func (s *evidenceTrialStore) loadSources(q evidencefixture.Input) {
	s.chunks = nil
	s.edges = nil
	if q.Group == "ordinary" || q.Group == "approx" {
		return
	}
	for i, text := range q.Sources {
		id := fmt.Sprintf("%d-%d", q.ID, i)
		row := graph.ChunkSearchRow{ID: id, DocID: id, Domain: q.Domain, Text: text}
		s.chunks = append(s.chunks, row)
		if q.Group != "multi" {
			continue
		}
		words := terms(text)
		e := graph.EvidenceEdge{Passage: row, From: words[0], To: words[len(words)-1], Hop: 1, Type: "NEAR"}
		switch {
		case slices.Contains(words, "drives") || slices.Contains(words, "aziona"):
			e.Type, e.Confirmed = "DRIVES", true
		case slices.Contains(words, "connects") || slices.Contains(words, "collegato"):
			e.Type, e.Confirmed = "CONNECTS", true
		}
		s.edges = append(s.edges, e)
	}
}

// The scripted proposer tries every returned candidate, including decoys.
// It receives no gold labels or expected answer. This isolates verification
// from model behavior and cannot measure production model precision.
func trialAnswer(t *testing.T, st *evidenceTrialStore, q evidencefixture.Input) (string, markResult) {
	t.Helper()
	st.loadSources(q)
	s := &Server{store: st}
	ctx := s.evidenceContext(withDomain(t.Context(), q.Domain), q.Query, nil)
	e := evidenceFor(ctx)
	read := func(name string, args map[string]string) any {
		raw, _ := json.Marshal(args)
		out, err := s.execTool(ctx, name, raw)
		if err != nil {
			t.Fatalf("%d %s: %v", q.ID, name, err)
		}
		b, err := json.Marshal(out)
		if err != nil || len(b) > toolResultCap {
			t.Fatal(q.ID, err, len(b))
		}
		e.visible = append(e.visible, visibleTool{name, out})
		return out
	}
	out := read("search", map[string]string{"query": q.Query, "kind": "product"}).(searchOut)
	p := proposal{Sections: []assertion{}, Language: q.Lang}
	for _, h := range slices.Concat(out.Hits, out.Suggestions) {
		if q.Group != "ordinary" && q.Group != "approx" {
			continue
		}
		if h.Domain == nil || *h.Domain != q.Domain {
			t.Fatal("product scope")
		}
		detail := read("get_product", map[string]string{"id": h.ID}).(productDetailOut)
		a := assertion{Kind: "identity", Product: h.ProductID}
		if len(detail.Features) > 0 {
			f := detail.Features[0]
			a.Kind, a.Field, a.Value = "attribute", f.Feature.Name, f.Raw
		}
		p.Sections = append(p.Sections, a)
	}
	for i, h := range out.Context {
		if h.Domain == nil || *h.Domain != q.Domain {
			t.Fatal("passage scope")
		}
		if q.Group == "multi" {
			for _, other := range out.Context[i+1:] {
				p.Sections = append(p.Sections, assertion{Kind: "chain", Sources: []string{h.ID, other.ID}, ReverseSecond: true})
			}
		} else {
			p.Sections = append(p.Sections, assertion{Kind: "excerpt", Sources: []string{h.ID}})
		}
	}
	raw, _ := json.Marshal(p)
	text := e.validate(ctx, string(raw), true)
	return text, resolveMarks(text, e.seen, 10)
}

func TestIndependentClaimHoldout(t *testing.T) {
	rows, err := evidencefixture.Read()
	if err != nil {
		t.Fatal(err)
	}
	st := trialCatalogue(t, rows)
	type metrics struct{ N, Answered, Correct, Claims, Supported int }
	totals := map[string]metrics{}
	for _, q := range rows {
		text, marks := trialAnswer(t, st, q.Input)
		m := totals[q.Group]
		m.N++
		var ids []string
		for _, id := range marks.Products {
			ids = append(ids, strings.TrimPrefix(id, "trial.example:"))
		}
		ids = append(ids, marks.Chunks...)
		var gold []string
		for _, j := range q.Gold {
			gold = append(gold, fmt.Sprintf("%d-%d", q.ID, j))
		}
		if len(ids) > 0 {
			m.Answered++
		}
		for _, id := range ids {
			m.Claims++
			if slices.Contains(gold, id) && strings.Contains(text, q.Answer) {
				m.Supported++
			}
		}
		slices.Sort(ids)
		slices.Sort(gold)
		if slices.Equal(ids, gold) && strings.Contains(text, q.Answer) {
			m.Correct++
		}
		totals[q.Group] = m
	}
	for group, m := range totals {
		t.Logf("%s %+v", group, m)
		if m.Correct == 0 || 100*m.Supported < 98*m.Claims || group == "approx" && m.Claims != m.Supported {
			t.Errorf("%s insufficient claim support", group)
		}
	}
}

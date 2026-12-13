package graph

import (
	"slices"
	"testing"
)

func TestEvidenceNeighborhood(t *testing.T) {
	s := foldIntegrationStore(t)
	foldTestWrite(t, s, `CREATE (a:Entity {id:'a',key:'a',name:'Anchor',domain:'shop'}),
 (b:Entity {id:'b',key:'b',name:'Bridge',domain:'shop'}),
 (c:Entity {id:'c',key:'c',name:'Target',domain:'shop'}),
 (other:Entity {id:'x',key:'x',name:'Foreign',domain:'elsewhere'}),
 (d:Document {id:'d',domain:'shop',status:'done',document_date:'2026-03-01T00:00:00.000000000Z'}),
 (d2:Document {id:'page',domain:'shop',status:'done',document_date:'2026-04-01T00:00:00.000000000Z'}),
 (old:Document {id:'old',domain:'shop',status:'done',document_date:'2024-01-01T00:00:00.000000000Z'}),
 (draft:Document {id:'draft',domain:'shop',status:'pending'}),
 (d)-[:HAS_CHUNK]->(first:Chunk {id:'first',doc_id:'d',domain:'shop',text:'Anchor uses a bridge'}),
 (d)-[:HAS_CHUNK]->(:Chunk {id:'second',doc_id:'d',domain:'shop',text:'Bridge includes target'}),
 (d2)-[:HAS_CHUNK]->(:Chunk {id:'product',doc_id:'page',domain:'shop',text:'Product details'}),
 (old)-[:HAS_CHUNK]->(outside:Chunk {id:'outside',doc_id:'old',domain:'shop',text:'Older evidence'}),
 (draft)-[:HAS_CHUNK]->(pending:Chunk {id:'pending',doc_id:'draft',domain:'shop',text:'Not published'}),
 (first)-[:MENTIONS]->(a),(first)-[:MENTIONS]->(b),(pending)-[:MENTIONS]->(a),
 (a)-[:USES {doc_id:'d',chunk_id:'first',judge:'confirmed'}]->(b),
 (b)-[:INCLUDES {doc_id:'d',chunk_id:'second'}]->(c),
 (a)-[:USES {doc_id:'d',chunk_id:'second',low_confidence:true}]->(c),
 (a)-[:USES {doc_id:'d',chunk_id:'second',judge:'confirmed'}]->(other),
 (a)-[:USES {doc_id:'old',chunk_id:'outside',judge:'confirmed'}]->(c),
 (outside)-[:MENTIONS]->(a),(old)-[:REFS]->(ref:ProductRef {id:'variant-a'}),
 (d)-[:REFS]->(ref),(d2)-[:REFS]->(:ProductRef {id:'variant-b'}),
 (owner:Product {id:'owner',domain:'shop'})-[:HAS_VARIANT]->(:ProductVariant {id:'variant-a'}),
 (owner)-[:HAS_VARIANT]->(:ProductVariant {id:'variant-b'})`, nil)
	w, err := ParseDateWindow("2026-01-01", "2026-05-01")
	if err != nil {
		t.Fatal(err)
	}
	r := EvidenceRequest{Entities: []string{"a"}, Passages: []string{"first"}, Window: w, Scope: Exact("shop"), Limit: 200, Hops: 2}
	for _, tc := range []struct{ confirmedOnly, wantUnjudged bool }{
		{confirmedOnly: false, wantUnjudged: true},
		{confirmedOnly: true, wantUnjudged: false},
	} {
		s.confirmFacts = tc.confirmedOnly
		edges, err := s.SearchEvidence(t.Context(), r)
		if err != nil {
			t.Fatal(err)
		}
		ids := []string{}
		for _, e := range edges {
			if e.To == "x" || e.Passage.ID == "outside" || e.Passage.ID == "pending" || e.Passage.DocID == "" || e.Passage.DocumentDate == nil {
				t.Fatalf("ineligible %+v", e)
			}
			ids = append(ids, e.Passage.ID)
		}
		if !slices.Contains(ids, "first") || !slices.Contains(ids, "product") || slices.Contains(ids, "second") != tc.wantUnjudged {
			t.Fatalf("confirmedOnly=%v wantUnjudged=%v ids=%v", tc.confirmedOnly, tc.wantUnjudged, ids)
		}
	}
	// An in-window sibling must not become eligible through an old seed.
	r.Passages = []string{"outside"}
	edges, err := s.SearchEvidence(t.Context(), r)
	if err != nil {
		t.Fatal(err)
	}
	for _, edge := range edges {
		if edge.Passage.ID == "product" {
			t.Fatal("product bridge crossed the source date window")
		}
	}
}

func TestPassageOnlyDirectedEvidence(t *testing.T) {
	st := foldIntegrationStore(t)
	foldTestWrite(t, st, `CREATE (a:Entity {id:'a',domain:'shop'}),(b:Entity {id:'b',domain:'shop'}),
 (d:Document {id:'doc',domain:'shop',status:'done'}),
 (d)-[:HAS_CHUNK]->(c:Chunk {id:'seed',domain:'shop',doc_id:'doc',text:'alert signal on B'}),
 (c)-[:MENTIONS]->(b),(a)-[:DRIVES {doc_id:'doc',chunk_id:'seed',judge:'confirmed'}]->(b)`, nil)
	for _, domain := range []string{"shop", "other"} {
		edges, err := st.SearchEvidence(t.Context(), EvidenceRequest{Scope: Exact(domain), Passages: []string{"seed"}, Hops: 2, Limit: 200})
		if err != nil {
			t.Fatal(err)
		}
		found := slices.ContainsFunc(edges, func(e EvidenceEdge) bool {
			return e.From == "a" && e.To == "b" && e.Type == "DRIVES" && e.Confirmed && e.Passage.ID == "seed"
		})
		if found != (domain == "shop") || domain == "other" && len(edges) > 0 {
			t.Fatal(domain, edges)
		}
	}
}

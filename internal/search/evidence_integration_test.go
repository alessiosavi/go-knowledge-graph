package search_test

import (
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/alessiosavi/go-knowledge-graph/internal/graph"
	"github.com/alessiosavi/go-knowledge-graph/internal/graph/graphtest"
	"github.com/alessiosavi/go-knowledge-graph/internal/search"
)

// Eight independent chains. The answer passage deliberately has no query
// tokens. This tests retrieval and provenance, not generated answer quality.
func TestGraphEvidencePairs(t *testing.T) {
	st := graphtest.Store(t)
	ctx := t.Context()
	domain := uniqueToken(t)
	writer := windowTestWriter(t)
	params := map[string]any{"slug": domain}
	if err := writer(`CREATE (:Domain {id:$slug})`, params); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := writer(`MATCH (n) WHERE n.domain=$slug OR (n:Domain AND n.id=$slug) DETACH DELETE n`, params); err != nil {
			t.Error(err)
		}
	})
	type pair struct{ question, first, second string }
	var pairs []pair
	for i := range 8 {
		// Adjacent clock reads can coincide and collapse one of the hops.
		suffix := domain + strconv.Itoa(i)
		a, b, c := "a"+suffix, "b"+suffix, "c"+suffix
		write := func(x, y string) string {
			doc, err := st.UpsertDocument(ctx, graph.DocumentInput{Kind: "file", Source: uniqueSearchSource(t), Hash: "frozen", Domain: domain, DomainChosen: true})
			if err != nil {
				t.Fatal(err)
			}
			text := x + " uses " + y
			if err := st.PutChunks(ctx, doc.ID, []graph.Chunk{{Seq: 0, Text: text, End: len(text)}}); err != nil {
				t.Fatal(err)
			}
			id := doc.ID + "-c0"
			entities := []graph.EntityUpsert{{Key: graph.DomainKey(domain, graph.EntityKey(x)), Name: x, Type: "technology"}, {Key: graph.DomainKey(domain, graph.EntityKey(y)), Name: y, Type: "technology"}}
			facts := []graph.FactUpsert{{HeadKey: entities[0].Key, TailKey: entities[1].Key, Rel: "USES", Confidence: 0.98}}
			if err := st.UpsertExtractionOpts(ctx, doc.ID, id, "mock:1", entities, facts, graph.WriteOptions{Domain: domain}); err != nil {
				t.Fatal(err)
			}
			if err := st.SetStatus(ctx, doc.ID, graph.StatusDone, ""); err != nil {
				t.Fatal(err)
			}
			return id
		}
		pairs = append(pairs, pair{a + " dependencies", write(a, b), write(b, c)})
	}
	for _, mode := range []string{"baseline", "graph_one_hop", "graph_two_hop", "graph_ppr"} {
		var elapsed []time.Duration
		complete := 0
		for _, p := range pairs {
			opt := map[string]bool{}
			if mode != "baseline" {
				opt[mode] = true
			}
			start := time.Now()
			hits, err := search.Query(ctx, st, nil, p.question, "auto", 10, search.InScope(graph.Exact(domain)), search.WithEvalLegOverrides(opt))
			if err != nil {
				t.Fatal(err)
			}
			elapsed = append(elapsed, time.Since(start))
			var got []string
			for _, h := range hits {
				if h.Kind == "chunk" {
					got = append(got, h.ID)
				}
			}
			if len(got) == 0 || got[0] != p.first {
				t.Fatalf("%s direct passage lost: %v", mode, hits)
			}
			if slices.Contains(got, p.second) {
				complete++
			}
		}
		slices.Sort(elapsed)
		t.Logf("%s complete=%d/%d median=%s max=%s", mode, complete, len(pairs), elapsed[3], elapsed[7])
		want := 0
		if mode == "graph_two_hop" || mode == "graph_ppr" {
			want = len(pairs)
		}
		if complete != want {
			t.Errorf("%s complete %d want %d", mode, complete, want)
		}
	}
}

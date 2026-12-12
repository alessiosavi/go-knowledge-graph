package reteval

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alessiosavi/go-knowledge-graph/internal/graph"
	"github.com/alessiosavi/go-knowledge-graph/internal/reteval/evidencefixture"
	"github.com/alessiosavi/go-knowledge-graph/internal/search"
)

// Offline experiment only. A matching phrase nominates passages for a live
// read. No frequency statistic is evidence of a relationship.
type termDocument struct {
	domain, source, version string
	labels                  map[string]string // normalized label to scoped entity, type or explicit reference
	rows                    []graph.ChunkSearchRow
}
type occurrence struct {
	passages []string
	sources  map[string]bool
}
type phraseRecord struct {
	contexts                  map[string]*occurrence
	documents                 map[string]bool
	cohesion, distinctiveness float64
}
type snapshot struct {
	domain, version string
	phrases         map[string]*phraseRecord
}
type termExperiment struct{ current atomic.Pointer[snapshot] }

func observedPhrases(text string, visit func(string, []string)) {
	words := graph.ProductSearchTokens(graph.FoldProductSearchText(text))
	for i := range words {
		for j := i + 2; j <= min(len(words), i+5); j++ {
			visit(strings.Join(words[i:j], " "), words[max(0, i-8):min(len(words), j+8)])
		}
	}
}

// The caller publishes an entire eligible generation, so replaced and
// deleted sources cannot outlive their scope or source version.
func (x *termExperiment) publish(domain, version string, docs []termDocument) {
	s := &snapshot{domain, version, map[string]*phraseRecord{}}
	frequencies := map[string]int{}
	other := map[string]int{}
	seen := map[[2]string]bool{}
	for _, d := range docs {
		key := [2]string{d.domain, d.source}
		if seen[key] || d.version != version {
			continue
		}
		seen[key] = true
		for _, row := range d.rows {
			if row.Domain != d.domain {
				continue
			}
			if d.domain == domain {
				for _, w := range graph.ProductSearchTokens(graph.FoldProductSearchText(row.Text)) {
					frequencies[w]++
				}
			}
			observedPhrases(row.Text, func(p string, nearby []string) {
				if d.domain != domain {
					other[p]++
					return
				}
				r := s.phrases[p]
				if r == nil {
					r = &phraseRecord{contexts: map[string]*occurrence{}, documents: map[string]bool{}}
					s.phrases[p] = r
				}
				r.documents[d.source] = true
				var contextIDs []string
				for _, label := range nearby {
					if id := d.labels[label]; id != "" {
						contextIDs = append(contextIDs, id)
					}
				}
				slices.Sort(contextIDs)
				group := strings.Join(slices.Compact(contextIDs), " ")
				if group == "" {
					group = strings.Join(nearby, " ")
				}
				o := r.contexts[group]
				if o == nil {
					o = &occurrence{sources: map[string]bool{}}
					r.contexts[group] = o
				}
				o.passages = append(o.passages, row.ID)
				o.sources[d.source] = true
			})
		}
	}
	for p, r := range s.phrases {
		words := strings.Fields(p)
		n := float64(len(r.documents))
		r.distinctiveness = n / (n + float64(other[p]))
		r.cohesion = n / math.Sqrt(float64(frequencies[words[0]]*frequencies[words[len(words)-1]]))
	}
	x.current.Store(s)
}
func (x *termExperiment) lookup(domain, version, query string) map[string]float64 {
	s := x.current.Load()
	if s == nil || s.domain != domain || s.version != version {
		return nil
	}
	out := map[string]float64{}
	observedPhrases(query, func(p string, _ []string) {
		if r := s.phrases[p]; r != nil {
			for _, c := range r.contexts {
				for _, id := range c.passages {
					out[id] = max(out[id], r.cohesion*r.distinctiveness)
				}
			}
		}
	})
	return out
}
func TestDomainIsolationAndDocumentReplacement(t *testing.T) {
	var x termExperiment
	d := termDocument{"alpha", "one", "1", map[string]string{"motor": "entity:1", "valve": "type:7", "zx52": "ref:1"}, []graph.ChunkSearchRow{{Domain: "alpha", ID: "old", Text: "first expression motor valve ZX52"}}}
	x.publish("alpha", "1", []termDocument{d, d})
	if len(x.lookup("alpha", "1", "first expression")) != 1 || len(x.lookup("beta", "1", "first expression")) != 0 || len(x.lookup("alpha", "2", "first expression")) != 0 {
		t.Fatal("isolation, duplicate or freshness failure")
	}
	if group := x.current.Load().phrases["first expression"].contexts["entity:1 ref:1 type:7"]; group == nil || len(group.sources) != 1 || len(group.passages) != 1 {
		t.Fatal("reference grouping or source deduplication")
	}
	d.version = "2"
	d.rows = []graph.ChunkSearchRow{{Domain: "alpha", ID: "new", Text: "second expression"}}
	x.publish("alpha", "2", []termDocument{d})
	if len(x.lookup("alpha", "2", "first expression")) != 0 || len(x.lookup("alpha", "2", "second expression")) != 1 {
		t.Fatal("stale replacement")
	}
	x.publish("alpha", "3", nil)
	if len(x.lookup("alpha", "3", "second expression")) != 0 {
		t.Fatal("deleted source")
	}
}

type sourceFixture struct {
	gateStore
	rows []graph.ChunkSearchRow
}

func (s *sourceFixture) ChunkTextSearchInWindow(ctx context.Context, _ string, _ graph.Scope, limit int, _ graph.DateWindow) ([]graph.ChunkSearchRow, error) {
	return slices.Clone(s.rows[:min(len(s.rows), limit)]), ctx.Err()
}

// Rotate three arms over identical candidate order. Score complete support
// at the three-passage budget, separately from first-passage quality.
func TestPairedEvidenceHoldout(t *testing.T) {
	cases, err := evidencefixture.Read()
	if err != nil {
		t.Fatal(err)
	}
	var docs []termDocument
	counts := map[string]int{}
	var corpus [2]termExperiment
	for _, q := range cases {
		counts[q.Group]++
		for j, text := range q.Sources {
			id := fmt.Sprintf("%d-%d", q.ID, j)
			docs = append(docs, termDocument{q.Domain, id, "1", nil, []graph.ChunkSearchRow{{ID: id, DocID: id, Domain: q.Domain, Text: text}}})
		}
	}
	if len(cases) != 350 || counts["term"] != 100 || counts["ordinary"] != 100 || counts["approx"] != 100 || counts["multi"] != 50 {
		t.Fatal(counts)
	}
	start := time.Now()
	for i, domain := range []string{"marine", "studio"} {
		corpus[i].publish(domain, "1", docs)
	}
	t.Log("snapshot build", time.Since(start))
	var elapsed [3][]time.Duration
	var complete, first [3]int
	paired := map[string][][]float64{}
	offset := 0
	for _, q := range cases {
		st := &sourceFixture{}
		for range q.Sources {
			st.rows = append(st.rows, docs[offset].rows[0])
			offset++
		}
		// Do not confuse product candidate precision with passage recall.
		if q.Group != "term" && q.Group != "multi" {
			continue
		}
		scope := graph.Exact(q.Domain)
		var scores [3]float64
		for i := range 3 {
			arm := (q.ID + i) % 3
			start = time.Now()
			var hits []search.Hit
			if arm == 0 {
				hits, err = search.Query(t.Context(), st, nil, q.Query, "chunk", 20, search.InScope(scope))
				if err != nil {
					t.Fatal(err)
				}
			} else {
				evidence := search.NewCoordinator(t.Context(), st, nil, scope).Start(q.Query, q.Query, graph.DateWindow{})()
				if evidence.Incomplete {
					t.Fatal(q.ID)
				}
				hits = evidence.Passages
				if arm == 2 {
					x := &corpus[0]
					if q.Domain == "studio" {
						x = &corpus[1]
					}
					rank := x.lookup(q.Domain, "1", q.Query)
					slices.SortStableFunc(hits, func(a, b search.Hit) int {
						if rank[a.ID] > rank[b.ID] {
							return -1
						}
						if rank[a.ID] < rank[b.ID] {
							return 1
						}
						return 0
					})
				}
			}
			elapsed[arm] = append(elapsed[arm], time.Since(start))
			var ids []int
			for _, h := range hits[:min(3, len(hits))] {
				if h.Domain != q.Domain {
					t.Fatal("cross-domain hit")
				}
				_, tail, _ := strings.Cut(h.ID, "-")
				id, err := strconv.Atoi(tail)
				if err != nil {
					t.Fatal(err)
				}
				ids = append(ids, id)
			}
			if len(ids) > 0 && slices.Contains(q.Gold, ids[0]) {
				first[arm]++
				scores[arm] = 1
			}
			if !slices.ContainsFunc(q.Gold, func(id int) bool { return !slices.Contains(ids, id) }) {
				complete[arm]++
			}
		}
		// Adjacent translations share a family.
		if q.ID%2 == 0 {
			paired[q.Group] = append(paired[q.Group], nil)
		}
		j := len(paired[q.Group]) - 1
		paired[q.Group][j] = append(paired[q.Group][j], scores[1]-scores[0])
	}
	for i := range elapsed {
		slices.Sort(elapsed[i])
		t.Logf("arm=%d n=%d first_support=%d complete=%d p95=%s", i, len(elapsed[i]), first[i], complete[i], elapsed[i][len(elapsed[i])*95/100])
	}
	for group, values := range paired {
		stat := pairedBootstrap(values, CompareOptions{Resamples: 2000, Seed: 491, MinFamilies: 8})
		raw, _ := json.Marshal(stat)
		t.Logf("%s first support delta %s", group, raw)
	}
	if complete[1] != 150 {
		t.Errorf("incomplete supporting sets %v", complete)
	}
}

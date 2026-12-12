package graph

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// Optional offline adapter. Use a directory of frozen JSONL exports. Never
// queries a live catalogue or embedding provider.
func replayRows[T any](t *testing.T, dir, path string) []T {
	t.Helper()
	f, err := os.Open(filepath.Join(dir, path))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	d := json.NewDecoder(f)
	var rows []T
	for {
		var r T
		if err := d.Decode(&r); err == io.EOF {
			break
		} else if err != nil {
			t.Fatal(err)
		}
		rows = append(rows, r)
	}
	return rows
}

func TestNameReplay(t *testing.T) {
	dir := os.Getenv("GKG_REPLAY_DIR")
	if dir == "" {
		t.Skip("requires frozen name replay exports")
	}
	index := &ProductLinkIndex{}
	budget := productLinkBudget{maxRows: maxProductLinkRows}
	for _, p := range replayRows[Product](t, dir, os.Getenv("GKG_REPLAY_CATALOGUE")) {
		index.addProductSearchRow(p, &budget)
	}
	start := time.Now()
	index.postings = titlePostings(t.Context(), index.searchRows, 16<<20)
	index.discovery = buildNameIndexes(t.Context(), index.searchRows, os.Getenv("GKG_REPLAY_INDEX") != "deletion", 32<<20)
	if index.discovery == nil || index.searchOff {
		t.Fatal("index capped")
	}
	t.Log("catalogue", len(index.searchRows), "index build", time.Since(start))
	type query struct {
		QID, Group, Name, Split, Query, Kind, Variant string
		Generated                                     bool `json:"gen_matched"`
		Gold, Today                                   []string
		Labels                                        map[string]string
	}
	meanings := map[string][]string{}
	for _, r := range replayRows[struct {
		QID  string
		Hits []Product
	}](t, dir, "meaning-live.jsonl") {
		for _, h := range r.Hits {
			meanings[r.QID] = append(meanings[r.QID], h.ID)
		}
	}
	queries := replayRows[query](t, dir, "testset.jsonl")
	dev := map[string]bool{}
	for _, r := range queries {
		if r.Split == "dev" {
			for _, id := range r.Gold {
				dev[id] = true
			}
		}
	}
	var n, old1, new1, old3, new3, lost1, lost3, exactLost, partial int
	var latency []time.Duration
	var four, extra, generic, intrusions int
	add := func(query string, base, names []ProductSuggestion) []ProductSuggestion {
		var ids []string
		for _, b := range base {
			ids = append(ids, b.Product.ID)
		}
		if h, ok := AdditionalName(query, names, ids); ok {
			return append(slices.Clone(base), h)
		}
		return base
	}
	first := func(h []ProductSuggestion, gold []string) int {
		for i, s := range h {
			if slices.Contains(gold, s.Product.ID) {
				return i + 1
			}
		}
		return 100
	}
	for _, r := range queries {
		if r.Group == "generic" {
			generic++
			d, err := index.discover(t.Context(), r.Query, "", 20)
			if err != nil {
				t.Fatal(err)
			}
			b := d.Base
			for _, id := range meanings[r.QID] {
				b = append(b, ProductSuggestion{Product: Product{ID: id}})
			}
			top := MergeProductNames(b, nil, 3)
			if len(add(r.Query, top, d.Names)) > len(top) {
				intrusions++
			}
			continue
		}
		if r.Group == "real" || r.Split != "test" || r.Generated || len(r.Gold) == 0 || slices.ContainsFunc(r.Gold, func(id string) bool { return dev[id] }) {
			continue
		}
		start := time.Now()
		result, err := index.discover(t.Context(), r.Query, "", 20)
		if err != nil {
			t.Fatal(err)
		}
		if result.Partial {
			partial++
		}
		b := result.Base
		for _, id := range meanings[r.QID] {
			b = append(b, ProductSuggestion{Product: Product{ID: id}, Match: "meaning"})
		}
		baseline := MergeProductNames(b, nil, 20)
		candidate := add(r.Query, baseline[:min(3, len(baseline))], result.Names)
		if first(baseline, r.Gold) <= 4 {
			four++
		}
		if first(candidate, r.Gold) <= 4 {
			extra++
		}
		latency = append(latency, time.Since(start))
		a, c := first(baseline, r.Gold), first(candidate, r.Gold)
		n++
		if a == 1 {
			old1++
		}
		if c == 1 {
			new1++
		}
		if a <= 3 {
			old3++
		}
		if c <= 3 {
			new3++
		}
		if a == 1 && c > 1 {
			lost1++
			if r.Variant == "exact" {
				exactLost++
			}
			t.Log("lost top 1", r.QID, c)
		}
		if a <= 3 && c > 3 {
			lost3++
		}
	}
	if n == 0 {
		t.Fatal("empty test split")
	}
	slices.Sort(latency)
	t.Logf("n=%d hit1 %d -> %d hit3 %d -> %d lost1 %d lost3 %d exactLost %d partial %d p50 %s p95 %s p99 %s", n, old1, new1, old3, new3, lost1, lost3, exactLost, partial, latency[n/2], latency[n*95/100], latency[n*99/100])
	t.Logf("availability ordinary=%d plus suggestion=%d generic=%d/%d", four, extra, intrusions, generic)
	if n != 946 || extra < 881 || lost1 > 0 || exactLost > 0 || lost3 > 0 || partial > 0 || latency[n*95/100] >= 50*time.Millisecond {
		t.Error("name replay missed a quality, coverage or latency gate")
	}
	type stats struct{ N, Changed, Lost, Gained int }
	byKind := map[string]stats{}
	for _, r := range replayRows[query](t, dir, "logq.jsonl") {
		k := 20
		if r.Kind == "auto" {
			k = 3
		}
		d, err := index.discover(t.Context(), r.Query, "", k)
		if err != nil {
			t.Fatal(err)
		}
		var base []ProductSuggestion
		for _, id := range r.Today[:min(len(r.Today), k)] {
			base = append(base, ProductSuggestion{Product: Product{ID: id}})
		}
		if len(d.Base) > 0 && d.Base[0].Match == "exact" && len(base) > 0 && base[0].Product.ID == d.Base[0].Product.ID {
			base[0].Match = "exact"
		}
		candidate := add(r.Query, base, d.Names)
		ids := func(h []ProductSuggestion) []string {
			var ids []string
			for _, p := range h {
				ids = append(ids, p.Product.ID)
			}
			return ids
		}
		a, b := ids(base), ids(candidate)
		s := byKind[r.Kind]
		s.N++
		if !slices.Equal(a, b) {
			s.Changed++
		}
		for id, label := range r.Labels {
			if label == "fit" && slices.Contains(a, id) != slices.Contains(b, id) {
				if slices.Contains(a, id) {
					s.Lost++
				} else {
					s.Gained++
				}
			}
		}
		byKind[r.Kind] = s
	}
	for k, v := range byKind {
		t.Logf("%s %+v", k, v)
		if v.Lost > 0 {
			t.Errorf("%s lost labelled fits", k)
		}
	}
}

// Product questions are scored using only the shuffled observed records.
// The independent answers are consulted after candidate selection.
func TestIndependentCatalogueHoldout(t *testing.T) {
	type trial struct {
		ID                           int
		Group, Query, Domain, Answer string
		Sources                      []string
		Gold                         []int
	}
	rows := replayRows[trial](t, "../../eval/retrieval/evidence", "questions.jsonl")
	var index ProductLinkIndex
	budget := productLinkBudget{maxRows: 1000}
	for _, q := range rows {
		if q.Group != "ordinary" && q.Group != "approx" {
			continue
		}
		for j, source := range q.Sources {
			fields := strings.Split(source, " — ")
			p := Product{ID: fmt.Sprintf("%d-%d", q.ID, j), Domain: q.Domain, Title: fields[0]}
			p.Category, p.Brand, _ = strings.Cut(fields[1], " (")
			p.Brand = strings.TrimSuffix(p.Brand, ")")
			index.addProductSearchRow(p, &budget)
		}
	}
	index.postings = titlePostings(t.Context(), index.searchRows, 16<<20)
	index.discovery = buildNameIndexes(t.Context(), index.searchRows, true, 32<<20)
	type metrics struct{ N, Base, Available, Proposed, Supported, Rejected int }
	for _, group := range []string{"ordinary", "approx"} {
		var m metrics
		for _, q := range rows {
			if q.Group != group {
				continue
			}
			m.N++
			d, err := index.discover(t.Context(), q.Query, q.Domain, 20)
			if err != nil || d.Partial {
				t.Fatal(q.ID, err, d.Partial)
			}
			ids := []string{}
			for _, h := range d.Base[:min(3, len(d.Base))] {
				if h.Product.Domain != q.Domain {
					t.Fatal("cross-domain title")
				}
				ids = append(ids, h.Product.ID)
			}
			gold := fmt.Sprintf("%d-%d", q.ID, q.Gold[0])
			if slices.Contains(ids, gold) {
				m.Base++
			}
			if candidate, ok := AdditionalName(q.Query, d.Names, ids); ok {
				if candidate.Product.Domain != q.Domain {
					t.Fatal("cross-domain suggestion")
				}
				m.Proposed++
				ids = append(ids, candidate.Product.ID)
				if candidate.Product.ID == gold {
					m.Supported++
				} else {
					m.Rejected++
				}
			}
			if slices.Contains(ids, gold) {
				m.Available++
			}
		}
		t.Logf("%s %+v", group, m)
		if m.N != 100 || m.Available < m.Base || group == "ordinary" && m.Base != 100 {
			t.Fatal(group, m)
		}
	}
}

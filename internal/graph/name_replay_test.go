package graph

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"slices"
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
	lex, err := loadNameVocabulary(os.Getenv("GKG_REPLAY_WORD_LISTS"), os.Getenv("GKG_REPLAY_LOCALE"))
	if err != nil || lex == nil {
		t.Fatal("word lists required", err)
	}
	index := &ProductLinkIndex{}
	budget := productLinkBudget{maxRows: maxProductLinkRows}
	for _, p := range replayRows[Product](t, dir, os.Getenv("GKG_REPLAY_CATALOGUE")) {
		index.addProductSearchRow(p, &budget)
	}
	start := time.Now()
	index.postings = titlePostings(t.Context(), index.searchRows, 16<<20)
	index.discovery = buildNameIndexes(t.Context(), index.searchRows, lex, 32<<20)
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
	first := func(h []ProductSuggestion, gold []string) int {
		for i, s := range h {
			if slices.Contains(gold, s.Product.ID) {
				return i + 1
			}
		}
		return 100
	}
	for _, r := range queries {
		if r.Split != "test" || r.Generated || len(r.Gold) == 0 || slices.ContainsFunc(r.Gold, func(id string) bool { return dev[id] }) {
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
		candidate := MergeProductNames(b, result.Names, 20)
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
	if new1*100 < n*84 || new3*100 < n*89 || exactLost > 0 || lost3 > 0 || partial > 0 || latency[n*95/100] >= 200*time.Millisecond {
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
		candidate := MergeProductNames(base, d.Names, k)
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
		if v.Lost > v.Gained {
			t.Errorf("%s lost labelled fits", k)
		}
	}
}

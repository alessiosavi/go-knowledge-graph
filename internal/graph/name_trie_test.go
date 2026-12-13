package graph

import (
	"fmt"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/alessiosavi/GoGPUtils/stringutil"
)

func TestTrieAgreement(t *testing.T) {
	words := []string{"très", "løpe", "løpen", "lämpen", "灯泡水蓝色", "灯泡蓝水色", "lamp", "lamps", "lampen", "xyxyxy", "xxyyxy", "étoile"}
	var tree nameTrie
	for i, w := range words {
		tree.insert(w, i)
	}
	for _, q := range append(words, "lmap", "lampne", "灯泡蓝水", "étoile", "xxyyxx") {
		got := map[int]int{}
		tree.walk(t.Context(), q, 2, func(i, d int) bool { got[i] = d; return true })
		for i, w := range words {
			want := stringutil.DamerauLevenshteinDistance(q, w)
			if d, ok := got[i]; ok != (want <= 2) || ok && d != want {
				t.Errorf("%s to %s got %d,%v want %d", q, w, d, ok, want)
			}
		}
	}
}

func TestNameIndexComparison(t *testing.T) {
	dir := os.Getenv("GKG_REPLAY_DIR")
	if dir == "" {
		t.Skip("requires frozen catalogue")
	}
	rows := replayRows[Product](t, dir, os.Getenv("GKG_REPLAY_CATALOGUE"))
	queries := replayRows[struct{ Query string }](t, dir, "testset.jsonl")
	for _, scale := range []int{1, 10, 100} {
		if os.Getenv("GKG_SCALE") != fmt.Sprint(scale) {
			continue
		}
		var productIndex ProductLinkIndex
		budget := productLinkBudget{maxRows: maxProductLinkRows}
		for i := range scale {
			for _, p := range rows {
				if i > 0 {
					p.ID = fmt.Sprintf("%d-%s", i, p.ID)
					p.Title = fmt.Sprintf("%s %d", p.Title, i)
				}
				productIndex.addProductSearchRow(p, &budget)
			}
		}
		if productIndex.searchOff {
			t.Fatalf("base title index capped at %dx", scale)
		}
		productIndex.postings = titlePostings(t.Context(), productIndex.searchRows, 16<<20)
		for _, trie := range []bool{false, true} {
			start := time.Now()
			productIndex.discovery = buildNameIndexes(t.Context(), productIndex.searchRows, trie, 32<<20)
			if productIndex.discovery == nil {
				t.Logf("%dx trie=%v capped", scale, trie)
				continue
			}
			elapsed := time.Since(start)
			var bytes, active, estimate int
			for _, idx := range productIndex.discovery {
				if idx == nil {
					continue
				}
				bytes += cap(idx.tree)*16 + cap(idx.deletes)*8
				estimate += idx.estimatedBytes
				for _, term := range idx.terms {
					if term.approximate && len(term.postings) > 0 {
						active++
					}
				}
			}
			var times []time.Duration
			var partial int
			for _, q := range queries[:min(500, len(queries))] {
				start = time.Now()
				got, err := productIndex.DiscoverProducts(t.Context(), q.Query, "", 20)
				if err != nil {
					t.Fatal(err)
				}
				if got.Partial {
					partial++
				}
				times = append(times, time.Since(start))
			}
			slices.Sort(times)
			t.Logf("%dx rows=%d trie=%v build=%v accelerator_bytes=%d estimate=%d active=%d p95=%v partial=%d", scale, len(productIndex.searchRows), trie, elapsed, bytes, estimate, active, times[len(times)*95/100], partial)
		}
	}
}

// A common word stops nominating candidates at the frequency limit. Its
// discarded rows should not use the budget needed for rare names.
func TestNameIndexCommonTermsLeaveRoomForRareNames(t *testing.T) {
	const groups = 160
	for _, trie := range []bool{false, true} {
		idx := indexNames(t.Context(), 31*groups+1, func(i int) namedFields {
			word := fmt.Sprintf("common%d", i%groups)
			if i == 31*groups {
				word = "veloria"
			}
			return namedFields{domain: "catalog", primary: []string{word}}
		}, trie, 64000)["catalog"]
		if idx == nil || idx.partial || idx.estimatedBytes > 64000 {
			t.Fatal("discarded entries exhausted the index")
		}
		hits := map[int]nameMatch{}
		remaining := 8192
		if !idx.match(t.Context(), []string{"velroia"}, hits, &remaining) || hits[31*groups].reason != "edit" || len(hits) != 1 {
			t.Fatal(hits)
		}
		if term := idx.terms[idx.compact["common0"]]; term.frequency != 31 || len(term.postings) != 0 {
			t.Fatal(term)
		}
	}
}

func TestNameIndexTwoWordFallback(t *testing.T) {
	// Repeated stems are too common on their own. Retain the numbered
	// models as distinct edit candidates when four-word spans do not fit.
	const size = 60
	for _, trie := range []bool{false, true} {
		idx := indexNames(t.Context(), size, func(i int) namedFields {
			return namedFields{domain: "catalog", primary: []string{"series", "nova", "veloria", fmt.Sprint(i)}}
		}, trie, 43000)["catalog"]
		if idx == nil || !idx.partial || idx.estimatedBytes > 43000 {
			t.Fatal("unexpected admission")
		}
		hits := map[int]nameMatch{}
		remaining := 8192
		if !idx.match(t.Context(), []string{"velroia", "28"}, hits, &remaining) || hits[28].reason != "edit" || len(hits) != 1 {
			t.Fatal(trie, hits)
		}
	}
}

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
			var bytes int
			for _, idx := range productIndex.discovery {
				if idx == nil {
					continue
				}
				bytes += cap(idx.tree)*16 + cap(idx.deletes)*8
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
			t.Logf("%dx rows=%d trie=%v build=%v accelerator_bytes=%d p95=%v partial=%d", scale, len(productIndex.searchRows), trie, elapsed, bytes, times[len(times)*95/100], partial)
		}
	}
}

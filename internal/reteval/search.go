package reteval

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/alessiosavi/go-knowledge-graph/internal/graph"
	"github.com/alessiosavi/go-knowledge-graph/internal/search"
)

func runSearches(ctx context.Context, d Deps, q Question, g resolvedGold, ks []int, depth int, scope graph.Scope, override search.Option) ([]SearchResult, error) {
	type variant struct{ name, text string }
	variants := []variant{{"question", q.Question}}
	if strings.TrimSpace(q.Keywords) != "" {
		variants = append(variants, variant{"keywords", q.Keywords})
	}
	var results []SearchResult
	for _, v := range variants {
		for _, kind := range q.Kinds {
			result := SearchResult{Kind: kind, Variant: v.name, Recall: map[string]float64{},
				RanksAtK: map[string][]int{}, Legs: map[string]map[string]int{}}
			if q.Stratum == "global" {
				result.ItemRecall = map[string]float64{}
			}
			if q.Stratum == "multi" || slices.Contains(q.Slices, "multi-hop") {
				result.EvidenceRecall = map[string]float64{}
			}
			var ranked []string
			var legs map[string]int
			for i, k := range ks {
				if depth == 0 || i == 0 {
					limit := k
					if depth > 0 {
						limit = depth
					}
					var err error
					var hits []search.Hit
					hits, legs, err = searchAt(ctx, d, v.text, kind, limit, scope, q.window, override)
					if err != nil {
						return nil, fmt.Errorf("reteval: %s/%s/%s at k=%d: %w", q.ID, kind, v.name, k, err)
					}
					ranked = make([]string, len(hits))
					for i, hit := range hits {
						if hit.Kind == "chunk" {
							ranked[i] = hit.ID
						}
					}
				}
				key := strconv.Itoa(k)
				cutoff := ranked[:min(k, len(ranked))]
				ranks := anchorRanks(g.anchors, cutoff)
				result.RanksAtK[key] = ranks
				result.Recall[key] = recallFromRanks(ranks, k)
				result.Legs[key] = legs
				if result.ItemRecall != nil {
					result.ItemRecall[key] = ItemRecallAtK(g.items, cutoff, k)
				}
				if result.EvidenceRecall != nil {
					result.EvidenceRecall[key] = 0
					if result.Recall[key] == 1 {
						result.EvidenceRecall[key] = 1
					}
				}
				if i == len(ks)-1 {
					result.Ranks, result.MRR = ranks, mrrFromRanks(ranks)
				}
			}
			results = append(results, result)
		}
	}
	return results, nil
}

func searchAt(ctx context.Context, d Deps, query, kind string, limit int, scope graph.Scope, window graph.DateWindow, override search.Option) ([]search.Hit, map[string]int, error) {
	legs := map[string]int{}
	observe := search.ObserveLegs(func(leg string, hits int) { legs[leg] = hits })
	hits, err := search.Query(ctx, d.Store, d.Embedder, query, kind, limit, search.InScope(scope), search.InDateWindow(window), override, observe)
	if err != nil {
		return nil, nil, err
	}
	return hits, legs, nil
}

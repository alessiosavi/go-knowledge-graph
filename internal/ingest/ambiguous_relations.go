package ingest

import (
	"slices"

	"github.com/alessiosavi/go-knowledge-graph/internal/extract"
)

// bindAmbiguousRelations restores relation candidates when each endpoint's
// mentions identify one entity. Appending preserves the original candidate
// indexes, and copying keeps the provider's raw replay input intact.
func bindAmbiguousRelations(result extract.ChunkResult, docScoped map[string]bool) (extract.ChunkResult, int, int) {
	if len(result.Diagnostics) == 0 {
		return result, 0, 0
	}
	type candidateKey struct {
		label      string
		head, tail int
	}
	var seen map[candidateKey]struct{}
	var bound, withheld int
	result.Diagnostics = slices.DeleteFunc(slices.Clone(result.Diagnostics), func(d extract.Diagnostic) bool {
		if d.Type != "ambiguous_relation" {
			return false
		}
		head := resolveAmbiguousEndpoint(result.Mentions, d.HeadCandidates, docScoped)
		tail := resolveAmbiguousEndpoint(result.Mentions, d.TailCandidates, docScoped)
		if head < 0 || tail < 0 {
			withheld++
			return false
		}
		if seen == nil {
			result.Candidates = slices.Clone(result.Candidates)
			seen = make(map[candidateKey]struct{}, len(result.Candidates))
			for _, c := range result.Candidates {
				seen[candidateKey{c.Label, c.Head, c.Tail}] = struct{}{}
			}
		}
		key := candidateKey{d.Label, head, tail}
		if _, ok := seen[key]; !ok {
			result.Candidates = append(result.Candidates, extract.Candidate{Label: d.Label, Head: head, Tail: tail, Score: d.Score})
			seen[key] = struct{}{}
		}
		bound++
		return true
	})
	return result, bound, withheld
}

func resolveAmbiguousEndpoint(mentions []extract.Mention, indices []int, docScoped map[string]bool) int {
	if len(indices) == 0 {
		return -1
	}
	best := indices[0]
	if best < 0 || best >= len(mentions) {
		return -1
	}
	for _, i := range indices[1:] {
		if i < 0 || i >= len(mentions) {
			return -1
		}
		m, chosen := mentions[i], mentions[best]
		if m.Start != chosen.Start || m.End != chosen.End || m.Text != chosen.Text || docScoped[m.Label] != docScoped[chosen.Label] {
			return -1
		}
		if m.Score > chosen.Score || (m.Score == chosen.Score && i < best) {
			best = i
		}
	}
	return best
}

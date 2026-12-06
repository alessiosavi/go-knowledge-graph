package ingest

import (
	"slices"

	"github.com/alessiosavi/go-knowledge-graph/internal/extract"
)

// BindAmbiguousRelations restores relation candidates when each endpoint's
// mentions identify one entity. It keeps the strongest score for each match
// while preserving original candidate indexes and the raw provider slices.
// Replay -mentions relation rows retain the raw provider score and take their
// disposition and stored-winner flag from the assessed occurrence, which uses
// the strongest matching bound score when binding raises the candidate's score.
// It returns the result and the counts of bound and withheld diagnostics.
func BindAmbiguousRelations(result extract.ChunkResult, entities []extract.Label) (extract.ChunkResult, int, int) {
	if len(result.Diagnostics) == 0 {
		return result, 0, 0
	}
	docScoped := documentScopedLabels(entities)
	type candidateKey struct {
		label      string
		head, tail int
	}
	var bestIndex map[candidateKey]int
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
		if bestIndex == nil {
			result.Candidates = slices.Clone(result.Candidates)
			bestIndex = make(map[candidateKey]int, len(result.Candidates))
			for i, c := range result.Candidates {
				key := candidateKey{c.Label, c.Head, c.Tail}
				if best, ok := bestIndex[key]; !ok || c.Score > result.Candidates[best].Score {
					bestIndex[key] = i
				}
			}
		}
		key := candidateKey{d.Label, head, tail}
		if i, ok := bestIndex[key]; ok {
			if d.Score > result.Candidates[i].Score {
				result.Candidates[i].Score = d.Score
			}
		} else {
			bestIndex[key] = len(result.Candidates)
			result.Candidates = append(result.Candidates, extract.Candidate{Label: d.Label, Head: head, Tail: tail, Score: d.Score})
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

package search

import (
	"cmp"
	"context"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/alessiosavi/go-knowledge-graph/internal/graph"
)

// EvidenceStore is an optional passage retrieval capability. The adapter
// applies the visibility policy and validates provenance in a single snapshot.
type EvidenceStore interface {
	EvidenceMode() string
	SearchEvidence(context.Context, graph.EvidenceRequest) ([]graph.EvidenceEdge, error)
}

func graphPassages(ctx context.Context, store Store, entities, base []Hit, q string, limit int, opt options) ([]Hit, bool) {
	st, ok := store.(EvidenceStore)
	if !ok {
		return base, false
	}
	mode := st.EvidenceMode()
	if opt.contextual && mode == "" {
		mode = "graph_two_hop"
	}
	for _, arm := range []string{"graph_one_hop", "graph_two_hop", "graph_ppr"} {
		if on, set := opt.legOverrides[arm]; set {
			if on {
				mode = arm
			} else if mode == arm {
				mode = ""
			}
		}
	}
	if mode == "" || limit < 2 || ctx.Err() != nil {
		return base, false
	}
	request := graph.EvidenceRequest{Scope: opt.scope, Window: opt.window, Limit: 200, Hops: 2}
	if mode == "graph_one_hop" {
		request.Hops = 1
	}
	phrase := func(s string) string {
		return " " + strings.Join(graph.ProductSearchTokens(graph.FoldProductSearchText(s)), " ") + " "
	}
	query := phrase(q)
	for _, h := range topHits(slices.Clone(entities), len(entities)) {
		name := phrase(h.Title)
		if (h.verifiedName || len(name) > 4 && strings.Contains(query, name)) && opt.scope.Contains(h.Domain) {
			if query == name && !opt.contextual {
				return base, false
			}
			if len(request.Entities) < 3 {
				request.Entities = append(request.Entities, h.ID)
			}
		}
	}
	for _, h := range base[:min(len(base), 5)] {
		if !opt.contextual || h.Direct || h.tier == 4 {
			request.Passages = append(request.Passages, h.ID)
		}
	}
	// Avoid unrelated graph drift for general queries without an anchor.
	if len(request.Entities) == 0 && (!opt.contextual || len(request.Passages) == 0) {
		return base, false
	}
	ctx, cancel := context.WithTimeout(ctx, 350*time.Millisecond)
	defer cancel()
	edges, err := st.SearchEvidence(ctx, request)
	if err != nil || ctx.Err() != nil {
		opt.recordLeg(mode, 0)
		slog.DebugContext(ctx, "search: graph expansion unavailable", "err", err)
		return base, false
	}
	edges = slices.DeleteFunc(slices.Clone(edges[:min(len(edges), request.Limit)]), func(e graph.EvidenceEdge) bool {
		p := e.Passage
		return !opt.scope.Contains(p.Domain) || p.ID == "" || p.DocID == "" || p.Text == "" || e.Hop < 1 || e.Hop > request.Hops || e.From == "" || e.To == ""
	})
	if len(edges) == 0 {
		opt.recordLeg(mode, 0)
		return base, false
	}
	ordered := rankEvidence(edges, request.Entities, mode == "graph_ppr" && len(request.Entities) > 0)
	opt.recordLeg(mode, len(ordered))
	if len(ordered) == 0 {
		return base, false
	}
	rows := map[string]graph.ChunkSearchRow{}
	for _, e := range edges {
		rows[e.Passage.ID] = e.Passage
	}
	if opt.contextual {
		// Keep direct phrases first. Expansion supplies additional contexts,
		// never an independent vote for an existing passage.
		out := slices.Clone(base)
		seen := map[string]bool{}
		for _, h := range base {
			seen[h.ID] = true
		}
		for _, id := range ordered {
			if seen[id] || len(out) >= limit+5 {
				continue
			}
			row := rows[id]
			hits := contextualHits([]Hit{{Kind: "chunk", ID: id, Domain: row.Domain, DocID: row.DocID, Title: row.Title, DocumentDate: row.DocumentDate, DocumentDateSource: row.DocumentDateSource}}, rows, q, 1)
			if len(hits) > 0 {
				hits[0].Direct = false
				out = append(out, hits[0])
			}
		}
		for i, h := range out {
			if h.Provenance != nil {
				// A question can share lexical rows across entity searches.
				// Keep relationship enrichment local to this expansion.
				proof := *h.Provenance
				proof.Relations = slices.Clone(proof.Relations)
				out[i].Provenance = &proof
			}
			for _, edge := range edges {
				if h.ID != edge.Passage.ID {
					continue
				}
				if out[i].Provenance == nil {
					out[i].Provenance = &Provenance{}
				}
				p := out[i].Provenance
				p.Relations = append(p.Relations, Relation{edge.From, edge.To, edge.Type, edge.Confirmed})
			}
		}
		reserveChainSupport(out)
		return out[:min(limit, len(out))], true
	}
	direct := make([]string, 0, len(base))
	byID := map[string]Hit{}
	for _, h := range base {
		direct = append(direct, h.ID)
		byID[h.ID] = h
	}
	scores := FuseRanks([][]string{direct, ordered})
	ids := slices.Sorted(maps.Keys(scores))
	slices.SortStableFunc(ids, func(a, b string) int { return cmp.Compare(scores[b], scores[a]) })
	// Preserve direct evidence at position one. Fill distinct documents
	// before adding further chunks from the same document.
	out := make([]Hit, 0, min(len(ids), limit))
	used := map[string]bool{}
	if len(base) > 0 {
		out = append(out, base[0])
		used[base[0].DocID] = true
	}
	var repeated []string
	appendHit := func(id string) {
		h, ok := byID[id]
		if !ok {
			p := rows[id]
			h = Hit{Kind: "chunk", Domain: p.Domain, ID: p.ID, DocID: p.DocID, Title: p.Title, DocumentDate: p.DocumentDate, DocumentDateSource: p.DocumentDateSource, Snippet: Snippet(p.Text, snippetQuery(q))}
		}
		h.Score = scores[id]
		out = append(out, h)
	}
	for _, id := range ids {
		if len(out) == limit {
			break
		}
		if len(base) > 0 && base[0].ID == id {
			continue
		}
		doc := rows[id].DocID
		if h, ok := byID[id]; ok {
			doc = h.DocID
		}
		if used[doc] {
			repeated = append(repeated, id)
			continue
		}
		used[doc] = true
		appendHit(id)
	}
	for _, id := range repeated[:min(len(repeated), limit-len(out))] {
		appendHit(id)
	}
	return out, true
}

// Only a confirmed continuation of a direct source can take the third
// context slot from a partial match. Keep the two leading interpretations
// and never replace a complete expression.
func reserveChainSupport(hits []Hit) {
	if len(hits) <= 3 || hits[2].tier >= 4 {
		return
	}
	for _, anchor := range hits[:2] {
		if anchor.tier < 4 || anchor.Provenance == nil {
			continue
		}
		for _, first := range anchor.Provenance.Relations {
			if !first.Confirmed || first.Type == "" || first.To == "" {
				continue
			}
			for i, h := range hits {
				if h.ID == anchor.ID || h.Domain != anchor.Domain || h.Provenance == nil {
					continue
				}
				for _, next := range h.Provenance.Relations {
					if first.Continues(next, false) || first.Continues(next, true) {
						if i > 2 {
							copy(hits[3:i+1], hits[2:i])
							hits[2] = h
						}
						return
					}
				}
			}
		}
	}
}

// Weighted personalized PageRank on the bounded, undirected evidence graph.
// Restart on the original entities. Run a fixed iteration count in edge order
// to make floating point sums and subsequent ID tie breaks reproducible.
func rankEvidence(edges []graph.EvidenceEdge, seeds []string, ppr bool) []string {
	scores := map[string]float64{}
	weights := make([]float64, len(edges))
	degree := map[string]float64{}
	for i, e := range edges {
		w := 1 / float64(e.Hop)
		if e.Confirmed {
			w *= 2
		}
		weights[i] = w
		degree[e.From] += w
		degree[e.To] += w
	}
	rank := map[string]float64{}
	if ppr {
		for _, s := range seeds {
			rank[s] = 1 / float64(len(seeds))
		}
		for range 12 {
			next := map[string]float64{}
			for _, s := range seeds {
				next[s] = 0.2 / float64(len(seeds))
			}
			for i, e := range edges {
				next[e.To] += 0.8 * rank[e.From] * weights[i] / degree[e.From]
				next[e.From] += 0.8 * rank[e.To] * weights[i] / degree[e.To]
			}
			rank = next
		}
	}
	for i, e := range edges {
		score := weights[i]
		if ppr {
			score *= rank[e.From] + rank[e.To]
		}
		if score > 0 {
			scores[e.Passage.ID] += score
		}
	}
	ids := slices.Sorted(maps.Keys(scores))
	slices.SortStableFunc(ids, func(a, b string) int { return cmp.Compare(scores[b], scores[a]) })
	return ids
}

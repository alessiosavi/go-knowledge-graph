package reteval

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/alessiosavi/go-knowledge-graph/internal/graph"
	"github.com/alessiosavi/go-knowledge-graph/internal/search"
)

type resolvedGold struct {
	anchors, items [][]string
	crossDomain    []string
}

type GoldStore interface {
	ResolveScope(context.Context, string) (graph.Scope, error)
	ChunksContainingInWindow(context.Context, string, graph.DateWindow) ([]graph.GoldChunk, error)
	search.Store
}

func resolveGold(ctx context.Context, st GoldStore, q Question, scope graph.Scope, exactSource, strict bool) (ManifestRow, string, error) {
	row := ManifestRow{ID: q.ID}
	var problems []string
	resolve := func(a Anchor) ([]GoldHit, error) {
		hits, err := st.ChunksContainingInWindow(ctx, a.Quote, q.window)
		if err != nil {
			return nil, err
		}
		var matches []GoldHit
		seen := map[string]bool{}
		for _, h := range hits {
			match := strings.HasSuffix(h.Source, a.Source)
			if exactSource {
				match = h.Source == a.Source
			}
			if !match {
				continue
			}
			if !scope.Contains(h.Domain) {
				row.CrossDomain = append(row.CrossDomain, h.ChunkID)
				continue
			}
			if !seen[h.ChunkID] {
				seen[h.ChunkID] = true
				matches = append(matches, GoldHit{ChunkID: h.ChunkID, Source: h.Source})
			}
		}
		switch {
		case len(matches) == 0:
			problems = append(problems, fmt.Sprintf("unresolved anchor: source=%q quote=%q", a.Source, a.Quote))
		case strict && len(matches) > 1:
			ids := make([]string, 0, len(matches))
			for _, m := range matches {
				ids = append(ids, m.ChunkID)
			}
			slices.Sort(ids)
			problems = append(problems, fmt.Sprintf("ambiguous anchor: source=%q quote=%q chunks=%q", a.Source, a.Quote, ids))
		}
		return matches, nil
	}
	for _, a := range q.Gold {
		hits, err := resolve(a)
		if err != nil {
			return row, "", err
		}
		row.Anchors = append(row.Anchors, hits)
	}
	for _, item := range q.AnswerItems {
		start := len(row.Anchors)
		for _, a := range item.Evidence {
			hits, err := resolve(a)
			if err != nil {
				return row, "", err
			}
			row.Anchors = append(row.Anchors, hits)
		}
		row.ItemStarts = append(row.ItemStarts, start)
	}
	if q.Stratum == "null" {
		for _, term := range q.Absent {
			hits, err := search.Query(ctx, st, nil, term, "chunk", 1, search.InScope(scope), search.InDateWindow(q.window))
			if err != nil {
				return row, "", err
			}
			if len(hits) > 0 {
				problems = append(problems, fmt.Sprintf("absent term has text-search hits: %q", term))
			}
		}
	}
	slices.Sort(row.CrossDomain)
	row.CrossDomain = slices.Compact(row.CrossDomain)
	return row, strings.Join(problems, "; "), nil
}

func (r ManifestRow) gold() resolvedGold {
	g := resolvedGold{crossDomain: r.CrossDomain}
	for _, matches := range r.Anchors {
		ids := make([]string, 0, len(matches))
		for _, m := range matches {
			ids = append(ids, m.ChunkID)
		}
		g.anchors = append(g.anchors, ids)
	}
	for i, start := range r.ItemStarts {
		end := len(g.anchors)
		if i+1 < len(r.ItemStarts) {
			end = r.ItemStarts[i+1]
		}
		var ids []string
		for _, anchorIDs := range g.anchors[start:end] {
			ids = append(ids, anchorIDs...)
		}
		g.items = append(g.items, ids)
	}
	return g
}

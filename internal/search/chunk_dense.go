package search

import (
	"cmp"
	"context"
	"log/slog"
	"slices"

	"github.com/alessiosavi/go-knowledge-graph/internal/graph"
)

const maxChunkANNDepth = 640

type chunkDenseStore interface {
	ChunkDenseEligible(context.Context, *bool, string, graph.Scope, graph.DateWindow) (bool, error)
	ChunkDenseRound(context.Context, []float64, int, graph.Scope, graph.DateWindow, string) ([]graph.ChunkDenseHit, error)
}

func eligibleChunkDense(ctx context.Context, st Store, space, kind string, opt options) chunkDenseStore {
	dense, ok := st.(chunkDenseStore)
	if !ok || space == "" || kind == "entity" {
		return nil
	}
	var override *bool
	if enabled, set := opt.legOverrides["chunk_dense"]; set {
		if !enabled {
			return nil
		}
		override = &enabled
	}
	readCtx, cancel := vectorReadContext(ctx)
	defer cancel()
	eligible, err := dense.ChunkDenseEligible(readCtx, override, space, opt.scope, opt.window)
	if err != nil {
		slog.WarnContext(ctx, "search: chunk dense readiness check failed", "err", err)
	}
	if err != nil || !eligible {
		return nil
	}
	return dense
}

func chunkDenseRanks(ctx context.Context, st chunkDenseStore, future *QueryEmbedding, limit, requested int, opt options, byID map[string]graph.ChunkSearchRow) []string {
	embedCtx, cancelEmbed := vectorBudget(ctx, queryProviderTimeout)
	vec, err := future.Wait(embedCtx)
	cancelEmbed()
	if err != nil || len(vec) == 0 {
		return nil
	}
	readCtx, cancel := vectorReadContext(ctx)
	defer cancel()

	best := make(map[string]graph.ChunkDenseHit)
	depth := 5 * min(limit, maxChunkANNDepth/5)
	for {
		rows, err := st.ChunkDenseRound(readCtx, vec, depth, opt.scope, opt.window, future.Space())
		if err != nil || readCtx.Err() != nil {
			if err != nil {
				slog.DebugContext(ctx, "search: chunk ANN round failed", "depth", depth, "err", err)
			}
			break
		}
		for _, row := range rows {
			best[row.ID] = row
		}
		if len(best) >= limit || depth == maxChunkANNDepth {
			break
		}
		depth = min(depth*2, maxChunkANNDepth)
	}
	ranked := make([]graph.ChunkDenseHit, 0, len(best))
	for _, hit := range best {
		ranked = append(ranked, hit)
	}
	slices.SortFunc(ranked, func(a, b graph.ChunkDenseHit) int {
		if byDistance := cmp.Compare(a.Distance, b.Distance); byDistance != 0 {
			return byDistance
		}
		return cmp.Compare(a.ID, b.ID)
	})
	size := min(limit, len(ranked))
	ids := make([]string, 0, size)
	for _, hit := range ranked[:size] {
		ids = append(ids, hit.ID)
		byID[hit.ID] = hit.ChunkSearchRow
	}
	opt.recordLeg("chunk_dense", len(ids))
	if len(ids) < requested {
		if observer, ok := st.(interface{ ObserveChunkDenseUnderfill() }); ok {
			observer.ObserveChunkDenseUnderfill()
		}
	}
	return ids
}

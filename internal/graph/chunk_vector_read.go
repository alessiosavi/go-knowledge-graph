package graph

import (
	"context"
	"fmt"
	"strings"

	"github.com/alessiosavi/go-knowledge-graph/internal/embed"
)

type ChunkDenseHit struct {
	ChunkSearchRow
	Distance float64
}

const chunkReadable = `m.phase = 'ready' AND m.space = $space AND m.target_generation = $generation AND m.indexed_generation = $generation`

func (s *Store) chunkReadParams(scope Scope, w DateWindow) (map[string]any, string) {
	params := s.chunkWriteParams(s.chunkVectors.generation)
	params["space"] = s.chunkVectors.space
	filters := []string{chunkInputEligible, chunkIndexed, `d.domain IN coalesce(m.approved_domains, $approved)`}
	if !scope.All() {
		params["domains"] = scope.Domains
		filters = append(filters, "d.domain IN $domains")
	}
	filters = append(filters, w.dateFilters("d", params)...)
	return params, strings.Join(filters, " AND ")
}

// ChunkDenseEligible checks the published generation and whether the request
// can see any indexed chunk before the query is sent to the embedder.
func (s *Store) ChunkDenseEligible(ctx context.Context, override *bool, space string, scope Scope, w DateWindow) (bool, error) {
	rt := s.chunkVectors
	enabled := rt.read
	if override != nil {
		enabled = rt.eval && *override
	}
	if !enabled || space == "" || space != rt.space || len(rt.cfg.Domains) == 0 {
		return false, nil
	}
	params, filters := s.chunkReadParams(scope, w)
	rows, err := s.runRead(ctx, chunkVectorMeta+`
WHERE `+chunkReadable+`
MATCH (d:Document)-[:HAS_CHUNK]->(ch:Chunk)
WHERE `+filters+`
RETURN ch.id AS id LIMIT 1`, params)
	return len(rows) > 0, err
}

// ChunkDenseRound filters the ANN candidates in the same graph snapshot
// as the generation fence and hydrates only live, in-scope owning documents.
func (s *Store) ChunkDenseRound(ctx context.Context, vec []float64, depth int, scope Scope, w DateWindow, space string) ([]ChunkDenseHit, error) {
	rt := s.chunkVectors
	if !rt.read && !rt.eval || len(rt.cfg.Domains) == 0 || space != rt.space {
		return nil, nil
	}
	if !embed.ValidChunkVector(vec, rt.dimension) {
		return nil, fmt.Errorf("graph: invalid chunk query embedding")
	}
	params, filters := s.chunkReadParams(scope, w)
	params["vec"], params["depth"] = vec, depth
	rows, err := s.runRead(ctx, chunkVectorMeta+`
WHERE `+chunkReadable+`
WITH m
CALL vector_search.search('chunk_vec', $depth, $vec) YIELD node, distance
WITH m, node AS ch, distance
MATCH (ch)<-[:HAS_CHUNK]-(d:Document)
WHERE `+filters+`
RETURN ch.id AS id, d.id AS doc_id, ch.text AS text, d.domain AS domain,
       d.title AS title, distance, `+documentDateColumns("d")+`
ORDER BY distance ASC, id ASC`, params)
	if err != nil {
		return nil, fmt.Errorf("graph: chunk vector search: %w", err)
	}
	hits := make([]ChunkDenseHit, 0, len(rows))
	for _, r := range rows {
		hits = append(hits, ChunkDenseHit{ChunkSearchRow: chunkSearchRow(r), Distance: getFloat(r, "distance")})
	}
	return hits, nil
}

package graph

import (
	"context"
	"time"
)

// ApprovedChunkVectorInputs retries a read once if a mutation overlaps it.
// The caller must recheck approval at commit.
func (s *Store) ApprovedChunkVectorInputs(ctx context.Context, generation string, claims []ChunkVectorInput) ([]ChunkVectorInput, error) {
	if !s.writesChunkVectors(generation) || len(claims) == 0 {
		return nil, nil
	}
	readCtx, cancel := context.WithTimeout(ctx, 350*time.Millisecond)
	defer cancel()
	params := s.chunkWriteParams(generation)
	params["ids"] = chunkClaimIDs(claims)
	revision := s.chunkApprovalRevision()
	for range 2 {
		rows, err := s.runRead(readCtx, chunkClaimQuery, params)
		if err != nil {
			return nil, err
		}
		live := matchingChunkClaims(claims, rows, s.chunkVectors.space)
		inputs := make([]ChunkVectorInput, 0, len(live))
		for _, claim := range claims {
			if current, ok := live[claim.ID]; ok {
				inputs = append(inputs, current)
			}
		}
		current := s.chunkApprovalRevision()
		if current == revision {
			return inputs, readCtx.Err()
		}
		revision = current
	}
	return nil, nil
}

func (s *Store) chunkApprovalRevision() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.chunkInputRevision
}

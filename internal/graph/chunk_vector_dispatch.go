package graph

import (
	"context"
	"time"
)

// ApprovedChunkVectorInputs rechecks live inputs under the mutation lock.
// The caller sends only after this returns and must recheck at commit.
func (s *Store) ApprovedChunkVectorInputs(ctx context.Context, generation string, claims []ChunkVectorInput) ([]ChunkVectorInput, error) {
	if !s.writesChunkVectors(generation) || len(claims) == 0 {
		return nil, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	readCtx, cancel := context.WithTimeout(ctx, 350*time.Millisecond)
	defer cancel()
	if err := readCtx.Err(); err != nil {
		return nil, err
	}
	params := s.chunkWriteParams(generation)
	params["ids"] = chunkClaimIDs(claims)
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
	return inputs, nil
}

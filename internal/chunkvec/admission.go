package chunkvec

import (
	"context"
	"fmt"

	"github.com/alessiosavi/go-knowledge-graph/internal/graph"
)

type memorySource interface {
	ChunkVectorMemoryBytes(context.Context) (int64, error)
}

// Admission reserves a conservative estimate for the proposed allocation.
// T6a2 replaces this estimate with pinned lifecycle measurements.
func Admission(st memorySource, limitMiB, dimension, bytesPerVector int) graph.ChunkVectorAdmission {
	reservePerVector := float64(bytesPerVector)
	if bytesPerVector == 0 {
		reservePerVector = 4096 + 8*float64(dimension)
	}
	return func(ctx context.Context, entries int) error {
		if limitMiB <= 0 || dimension <= 0 || reservePerVector <= 0 || entries <= 0 {
			return fmt.Errorf("chunk vector admission requires GKG_CHUNK_VECTORS_MEMORY_LIMIT_MIB and a positive allocation")
		}
		current, err := st.ChunkVectorMemoryBytes(ctx)
		if err != nil {
			return err
		}
		reserve := float64(entries) * reservePerVector
		ceiling := 0.75 * float64(limitMiB) * (1 << 20)
		if float64(current)+reserve > ceiling {
			return fmt.Errorf("chunk vector admission: tracked memory %d bytes plus %.0f reserved exceeds %.0f-byte ceiling", current, reserve, ceiling)
		}
		return nil
	}
}

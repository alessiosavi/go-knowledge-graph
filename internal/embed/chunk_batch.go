package embed

import (
	"context"
	"fmt"
	"math"
)

// ChunkInputBytes is a conservative input-token bound for prefix v1.
// A UTF-8 byte budget also bounds models that fall back to byte tokens.
const ChunkInputBytes = 8192

type ChunkBatchLimits struct {
	Inputs, InputBytes, RequestBytes int
}

func (l ChunkBatchLimits) ValidatePrefix() error {
	if l.Inputs <= 0 || l.InputBytes < ChunkInputBytes || l.RequestBytes < ChunkInputBytes {
		return fmt.Errorf("chunk vectors: embedder batch limits must support the prefix-v1 input bound")
	}
	return nil
}

type ChunkEntry struct {
	Vector    []float64
	Transient bool
	Permanent bool
}

// ChunkBatcher embeds one bounded request. A complete set of per-input
// statuses may accompany a request error that carries a retry hint.
type ChunkBatcher interface {
	ChunkBatchLimits() ChunkBatchLimits
	EmbedChunkBatch(context.Context, []string) ([]ChunkEntry, error)
}

func (f *Furls) ChunkBatchLimits() ChunkBatchLimits {
	return ChunkBatchLimits{Inputs: f.BatchOnceLimit(), InputBytes: ChunkInputBytes, RequestBytes: 32768}
}

func (f *Furls) EmbedChunkBatch(ctx context.Context, texts []string) ([]ChunkEntry, error) {
	limits := f.ChunkBatchLimits()
	bytes := 0
	for _, text := range texts {
		if len(text) > limits.InputBytes {
			return nil, fmt.Errorf("embed: chunk input exceeds batch token budget")
		}
		bytes += len(text)
	}
	if bytes > limits.RequestBytes {
		return nil, fmt.Errorf("embed: chunk request exceeds batch token budget")
	}
	entries, err := f.embedBatchOnce(ctx, texts, furlsChunkBatch)
	if entries == nil {
		return nil, err
	}
	out := make([]ChunkEntry, len(entries))
	for i, entry := range entries {
		switch {
		case ValidChunkVector(entry.Embedding, f.dim):
			out[i].Vector = entry.Embedding
		case chunkInputRejected(entry.ErrorCode):
			out[i].Permanent = true
		default:
			out[i].Transient = true
		}
	}
	return out, err
}

func chunkInputRejected(code string) bool {
	return code == "INVALID_INPUT" || code == "INPUT_TOO_LONG"
}

// ValidChunkVector also checks representability in the f16 cosine index.
func ValidChunkVector(vec []float64, dimension int) bool {
	if len(vec) != dimension || dimension <= 0 {
		return false
	}
	nonzero := false
	for _, x := range vec {
		if math.IsNaN(x) || math.IsInf(x, 0) || math.Abs(x) > 65504 {
			return false
		}
		nonzero = nonzero || math.Abs(x) >= 1.0/(1<<24)
	}
	return nonzero
}

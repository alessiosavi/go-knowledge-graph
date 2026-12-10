package embed

import (
	"context"
	"fmt"
	"math"
	"net/http/httptrace"
)

// ChunkInputBytes is a conservative input-token bound for prefix v1.
// A UTF-8 byte budget also bounds models that fall back to byte tokens.
const ChunkInputBytes = 8192

type ChunkBatchLimits struct {
	Inputs, InputBytes, RequestBytes int
}

type ChunkEntry struct {
	Vector    []float64
	Transient bool
	Permanent bool
}

// ChunkBatcher embeds one bounded request. Handoff runs when the request
// has been written to the transport, including a possible partial write.
type ChunkBatcher interface {
	ChunkBatchLimits() ChunkBatchLimits
	EmbedChunkBatch(context.Context, []string, func()) ([]ChunkEntry, error)
}

func (f *Furls) ChunkBatchLimits() ChunkBatchLimits {
	return ChunkBatchLimits{Inputs: f.BatchOnceLimit(), InputBytes: ChunkInputBytes, RequestBytes: 32768}
}

func (f *Furls) EmbedChunkBatch(ctx context.Context, texts []string, handoff func()) ([]ChunkEntry, error) {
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
	if handoff != nil {
		ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
			WroteRequest: func(httptrace.WroteRequestInfo) { handoff() },
		})
	}
	entries, err := f.EmbedBatchOnce(ctx, texts)
	if err != nil {
		return nil, err
	}
	out := make([]ChunkEntry, len(entries))
	for i, entry := range entries {
		switch {
		case ValidChunkVector(entry.Embedding, f.dim):
			out[i].Vector = entry.Embedding
		case entry.ErrorCode == "INVALID_INPUT" || entry.ErrorCode == "INPUT_TOO_LONG":
			out[i].Permanent = true
		default:
			out[i].Transient = true
		}
	}
	return out, nil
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

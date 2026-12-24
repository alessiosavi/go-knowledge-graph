package main

import (
	"context"
	"sync/atomic"
	"unicode/utf8"

	"github.com/alessiosavi/go-knowledge-graph/internal/embed"
	"github.com/alessiosavi/go-knowledge-graph/internal/llmusage"
)

func evalAgentInterrupted(err error, safety bool) bool {
	return safety && err != nil
}

type evalEmbeddingCounts struct {
	EmbedCalls  int `json:"embed_calls"`
	EmbedErrors int `json:"embed_errors"`
}

type evalEmbeddingStats struct {
	calls  atomic.Int64
	errors atomic.Int64
}

func (s *evalEmbeddingStats) counts() *evalEmbeddingCounts {
	if s == nil {
		return nil
	}
	return &evalEmbeddingCounts{EmbedCalls: int(s.calls.Load()), EmbedErrors: int(s.errors.Load())}
}

type evalEmbeddingStatsKey struct{}
type evalEmbeddingTelemetryKey struct{}

func withEvalEmbeddingStats(ctx context.Context) (context.Context, *evalEmbeddingStats) {
	if ctx.Value(evalEmbeddingTelemetryKey{}) == nil {
		return ctx, nil
	}
	stats := new(evalEmbeddingStats)
	return context.WithValue(ctx, evalEmbeddingStatsKey{}, stats), stats
}

type evalAgentEmbedder struct{ embed.Provider }

func (e evalAgentEmbedder) EmbedQuery(ctx context.Context, text string) ([]float64, error) {
	stats, _ := ctx.Value(evalEmbeddingStatsKey{}).(*evalEmbeddingStats)
	if stats != nil {
		stats.calls.Add(1)
	}
	size := len(text)
	if !utf8.ValidString(text) {
		// JSON encodes each invalid byte as the UTF-8 replacement character.
		size = len(string([]rune(text)))
	}
	vec, err := e.Provider.EmbedQuery(llmusage.WithEmbeddingBytes(ctx, size), text)
	if err != nil && stats != nil {
		stats.errors.Add(1)
	}
	return vec, err
}

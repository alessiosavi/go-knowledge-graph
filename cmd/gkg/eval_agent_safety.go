package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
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

func (opt evalAgentOptions) checkStopFile(stderr io.Writer) int {
	if opt.stopFile != "" {
		if err := opt.validateStopFile(); err != nil {
			fmt.Fprintf(stderr, "gkg eval-agent: %v\n", err)
			return 2
		}
	}
	return llmusage.CheckEvalStopFile(opt.stopFile, "gkg eval-agent", stderr)
}

func (opt evalAgentOptions) validateStopFile() error {
	for _, other := range []struct{ flag, path string }{
		{"--out", opt.out}, {"--ledger", opt.ledger}, {"--embed-ledger", opt.embedLedger},
	} {
		if other.path != "" && sameEvalFile(opt.stopFile, other.path) {
			return fmt.Errorf("--stop-file must refer to a different file than %s", other.flag)
		}
	}
	return nil
}

// sameEvalFile also compares files that do not exist yet: the same name in the
// same folder. Names that differ only in case count as equal, because some
// file systems treat them so.
func sameEvalFile(a, b string) bool {
	same := func(a, b string) bool {
		x, errA := os.Stat(a)
		y, errB := os.Stat(b)
		return errA == nil && errB == nil && os.SameFile(x, y)
	}
	return same(a, b) || strings.EqualFold(filepath.Base(a), filepath.Base(b)) && same(filepath.Dir(a), filepath.Dir(b))
}

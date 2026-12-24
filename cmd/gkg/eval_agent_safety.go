package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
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
	stop, stopInfo, err := evalStopPath(opt.stopFile)
	if err != nil {
		return fmt.Errorf("inspect --stop-file: %w", err)
	}
	for _, candidate := range []struct{ flag, path string }{
		{"--out", opt.out}, {"--ledger", opt.ledger}, {"--embed-ledger", opt.embedLedger},
	} {
		if candidate.path == "" {
			continue
		}
		path, info, err := evalStopPath(candidate.path)
		if err != nil {
			return fmt.Errorf("inspect %s: %w", candidate.flag, err)
		}
		if path == stop || (stopInfo != nil && info != nil && os.SameFile(stopInfo, info)) {
			return fmt.Errorf("--stop-file must refer to a different file than %s", candidate.flag)
		}
	}
	return nil
}

// evalStopPath also resolves a dangling link to a file that a run could create.
func evalStopPath(path string) (string, os.FileInfo, error) {
	info, err := os.Stat(path)
	if err == nil {
		resolved, err := filepath.Abs(path)
		return resolved, info, err
	}
	if !errors.Is(err, os.ErrNotExist) {
		return "", nil, err
	}
	for range 255 {
		dir, name := filepath.Split(path)
		// Resolve the directory before comparing two names that have no inode yet.
		if dir == "" {
			dir = "."
		}
		parent, err := filepath.EvalSymlinks(dir)
		if errors.Is(err, os.ErrNotExist) {
			resolved, err := filepath.Abs(path)
			return resolved, nil, err
		}
		if err != nil {
			return "", nil, err
		}
		path, err = filepath.Abs(filepath.Join(parent, name))
		if err != nil {
			return "", nil, err
		}
		entry, err := os.Lstat(path)
		if errors.Is(err, os.ErrNotExist) {
			return path, nil, nil
		}
		if err != nil {
			return "", nil, err
		}
		if entry.Mode()&os.ModeSymlink == 0 {
			return path, entry, nil
		}
		target, err := os.Readlink(path)
		if err != nil {
			return "", nil, err
		}
		if !filepath.IsAbs(target) {
			target = parent + string(filepath.Separator) + target
		}
		path = target
	}
	return "", nil, errors.New("too many symbolic links")
}

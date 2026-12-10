package chunkvec

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/alessiosavi/go-knowledge-graph/internal/embed"
	"github.com/alessiosavi/go-knowledge-graph/internal/graph"
)

type store interface {
	ChunkVectorState(context.Context) (graph.ChunkVectorState, error)
	ChunkVectorIngestBusy(context.Context) (bool, error)
	PendingChunkVectors(context.Context, string, string, int) ([]graph.ChunkVectorInput, error)
	AdmitChunkVectorBatch(context.Context, int) error
	DispatchChunkVectors(context.Context, string, []graph.ChunkVectorInput) ([]graph.ChunkVectorInput, error)
	CommitChunkVectors(context.Context, string, []graph.ChunkVectorResult) (int, error)
	RecordChunkVectorBackoff(context.Context, string, time.Time, int) error
	ClearChunkVectorBatch(context.Context, string, int) (bool, error)
	EnsureChunkVectorIndex(context.Context) error
	ChunkVectorStats(context.Context, string) (graph.ChunkVectorStats, error)
	AdvanceChunkVectorPhase(context.Context, string, graph.ChunkVectorPhase, graph.ChunkVectorPhase) error
}

type metrics interface {
	ChunkVectorCoverage(eligible, embedded, pending, parked int)
	ChunkVectorBatch(failed, tokens int)
}

type Worker struct {
	store   store
	batch   embed.ChunkBatcher
	metrics metrics
	cursor  string
}

func NewWorker(st store, batch embed.ChunkBatcher, obs metrics) *Worker {
	return &Worker{store: st, batch: batch, metrics: obs}
}

// Run uses one request per tick, leaving a gap for ingestion and other work.
func (w *Worker) Run(ctx context.Context) {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	var nextCoverage time.Time
	for ctx.Err() == nil {
		now := time.Now()
		if err := w.step(ctx, now); err != nil && ctx.Err() == nil {
			slog.WarnContext(ctx, "chunk vector worker", "err", err)
		}
		if w.metrics != nil && !now.Before(nextCoverage) {
			state, err := w.store.ChunkVectorState(ctx)
			if err == nil {
				_, err = w.coverage(ctx, state.TargetGeneration)
			}
			if err != nil && ctx.Err() == nil {
				slog.WarnContext(ctx, "chunk vector coverage", "err", err)
			}
			nextCoverage = now.Add(time.Minute)
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

func (w *Worker) step(ctx context.Context, now time.Time) error {
	state, err := w.store.ChunkVectorState(ctx)
	if err != nil || state.TargetGeneration == "" || now.Before(state.RetryAt) {
		return err
	}
	busy, err := w.store.ChunkVectorIngestBusy(ctx)
	if err != nil || busy {
		return err
	}

	generation := state.TargetGeneration
	switch state.Phase {
	case graph.ChunkVectorClearing:
		done, err := w.store.ClearChunkVectorBatch(ctx, generation, 256)
		if err != nil || !done {
			return err
		}
		if err := w.store.EnsureChunkVectorIndex(ctx); err != nil {
			return err
		}
		w.cursor = ""
		return w.store.AdvanceChunkVectorPhase(ctx, generation, state.Phase, graph.ChunkVectorBackfilling)
	case graph.ChunkVectorValidating:
		stats, err := w.coverage(ctx, generation)
		if err != nil {
			return err
		}
		next := graph.ChunkVectorBackfilling
		if stats.Validated() {
			next = graph.ChunkVectorReady
		}
		return w.store.AdvanceChunkVectorPhase(ctx, generation, state.Phase, next)
	case graph.ChunkVectorReady:
		if !state.Ready() {
			return nil
		}
		fallthrough
	case graph.ChunkVectorBackfilling:
		return w.processPending(ctx, now, state)
	}
	return nil
}

func (w *Worker) coverage(ctx context.Context, generation string) (graph.ChunkVectorStats, error) {
	stats, err := w.store.ChunkVectorStats(ctx, generation)
	if err == nil && w.metrics != nil {
		w.metrics.ChunkVectorCoverage(stats.Eligible, stats.Embedded, stats.Pending, stats.Parked)
	}
	return stats, err
}

func (w *Worker) processPending(ctx context.Context, now time.Time, state graph.ChunkVectorState) error {
	limits := w.batch.ChunkBatchLimits()
	if limits.Inputs <= 0 || limits.InputBytes <= 0 || limits.RequestBytes < limits.InputBytes {
		return fmt.Errorf("chunk vectors: incompatible embedder batch limits")
	}
	pending, err := w.store.PendingChunkVectors(ctx, state.TargetGeneration, w.cursor, limits.Inputs)
	if err != nil {
		return err
	}
	if len(pending) == 0 {
		if w.cursor != "" {
			w.cursor = ""
			return nil
		}
		if state.Phase == graph.ChunkVectorBackfilling {
			stats, err := w.coverage(ctx, state.TargetGeneration)
			if err == nil && stats.Validated() {
				err = w.store.AdvanceChunkVectorPhase(ctx, state.TargetGeneration, state.Phase, graph.ChunkVectorValidating)
			}
			return err
		}
		return nil
	}
	bytes := 0
	n := 0
	for _, item := range pending {
		if len(item.Text) > limits.InputBytes {
			return fmt.Errorf("chunk vectors: input exceeds embedder token budget")
		}
		if bytes+len(item.Text) > limits.RequestBytes || n >= limits.Inputs {
			break
		}
		bytes += len(item.Text)
		n++
	}
	pending = pending[:n]
	if err := w.store.AdmitChunkVectorBatch(ctx, len(pending)); err != nil {
		return err
	}
	w.cursor = pending[len(pending)-1].ID
	items, err := w.store.DispatchChunkVectors(ctx, state.TargetGeneration, pending)
	if err != nil || len(items) == 0 {
		return err
	}
	return w.send(ctx, now, state, items)
}

func (w *Worker) send(ctx context.Context, now time.Time, state graph.ChunkVectorState, items []graph.ChunkVectorInput) error {
	texts := make([]string, len(items))
	for i, item := range items {
		texts[i] = item.Text
	}
	requestCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	start := time.Now()
	results, err := w.batch.EmbedChunkBatch(requestCtx, texts)
	now = now.Add(time.Since(start))
	requestErr := requestCtx.Err()
	cancel()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	transient := err != nil || requestErr != nil || len(results) != len(items)
	var successes, failures []graph.ChunkVectorResult
	var failed, tokens int
	if transient {
		failed = len(items)
	} else {
		for i, result := range results {
			item := items[i]
			switch {
			case result.Transient:
				transient = true
				failed++
			case result.Permanent:
				failures = append(failures, graph.ChunkVectorResult{ChunkVectorInput: item, PermanentFailure: true})
				failed++
			case len(result.Vector) != 0:
				successes = append(successes, graph.ChunkVectorResult{ChunkVectorInput: item, Vector: result.Vector})
				tokens += (len(item.Text) + 3) / 4
			default:
				transient = true
				failed++
			}
		}
	}
	if w.metrics != nil {
		w.metrics.ChunkVectorBatch(failed, tokens)
	}

	generation := state.TargetGeneration
	if transient {
		prior := min(8, max(0, state.TransientFailures))
		retry := min(15*time.Minute, 5*time.Second<<prior)
		if err := w.store.RecordChunkVectorBackoff(ctx, generation, now.Add(retry), prior+1); err != nil {
			return err
		}
		slog.WarnContext(ctx, "chunk vectors: transient embedding failure", "retry_in", retry, "failed_entries", failed, "err", err)
		// Usable vectors can commit. No item is penalized during an outage.
	} else {
		successes = append(successes, failures...)
		if state.TransientFailures != 0 {
			if err := w.store.RecordChunkVectorBackoff(ctx, generation, time.Time{}, 0); err != nil {
				return err
			}
		}
	}

	if len(successes) > 0 {
		_, err := w.store.CommitChunkVectors(ctx, generation, successes)
		return err
	}
	return nil
}

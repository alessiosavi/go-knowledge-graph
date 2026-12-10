package chunkvec

import (
	"context"
	"crypto/rand"
	"errors"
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
	HoldChunkVectorWorkerLease(context.Context, string) (bool, error)
	ReleaseChunkVectorWorkerLease(context.Context, string) error
	DispatchChunkVectors(context.Context, string, string, []graph.ChunkVectorInput, func([]graph.ChunkVectorInput, func())) ([]string, error)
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
	ChunkVectorPossibleUnapprovedDispatch()
}

type Worker struct {
	store        store
	batch        embed.ChunkBatcher
	metrics      metrics
	cursor       string
	owner        string
	nextBusyStep time.Time
}

func NewWorker(st store, batch embed.ChunkBatcher, obs metrics) *Worker {
	return &Worker{store: st, batch: batch, metrics: obs}
}

const busyStepInterval = 5 * time.Second

// Run paces backfill and renews the database-backed sender lease each tick.
func (w *Worker) Run(ctx context.Context) {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	defer func() {
		if w.owner == "" {
			return
		}
		releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
		defer cancel()
		if err := w.store.ReleaseChunkVectorWorkerLease(releaseCtx, w.owner); err != nil {
			slog.WarnContext(releaseCtx, "chunk vectors: release worker lease", "err", err)
		}
	}()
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
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if w.owner == "" {
		w.owner = rand.Text()
	}
	held, err := w.store.HoldChunkVectorWorkerLease(ctx, w.owner)
	if err != nil || !held {
		return err
	}
	state, err := w.store.ChunkVectorState(ctx)
	if err != nil || state.TargetGeneration == "" || now.Before(state.RetryAt) {
		return err
	}
	busy, err := w.store.ChunkVectorIngestBusy(ctx)
	if err != nil {
		return err
	}
	clearLimit := 256
	if busy {
		if now.Before(w.nextBusyStep) {
			return nil
		}
		w.nextBusyStep = now.Add(busyStepInterval)
		clearLimit = 16
	}

	generation := state.TargetGeneration
	switch state.Phase {
	case graph.ChunkVectorClearing:
		done, err := w.store.ClearChunkVectorBatch(ctx, generation, clearLimit)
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
		return w.processPending(ctx, now, state, busy)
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

func (w *Worker) processPending(ctx context.Context, now time.Time, state graph.ChunkVectorState, busy bool) error {
	limits := w.batch.ChunkBatchLimits()
	if limits.Inputs <= 0 || limits.InputBytes <= 0 || limits.RequestBytes < limits.InputBytes {
		return fmt.Errorf("chunk vectors: incompatible embedder batch limits")
	}
	limits.Inputs = min(limits.Inputs, 32)
	if busy {
		limits.Inputs = 1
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
	requestCtx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	start := time.Now()
	transient, err := w.send(requestCtx, ctx, state.TargetGeneration, pending)
	if err != nil {
		return err
	}
	if transient {
		prior := min(8, max(0, state.TransientFailures))
		retry := min(15*time.Minute, 5*time.Second<<prior)
		retryAt := now.Add(time.Since(start)).Add(retry)
		slog.WarnContext(ctx, "chunk vectors: transient embedding failure", "retry_in", retry)
		return w.store.RecordChunkVectorBackoff(ctx, state.TargetGeneration, retryAt, prior+1)
	}
	if state.TransientFailures != 0 && requestCtx.Err() == nil {
		return w.store.RecordChunkVectorBackoff(ctx, state.TargetGeneration, time.Time{}, 0)
	}
	return nil
}

// send isolates a request-wide input rejection by bisection. The original
// batch bounds the number of attempts and every child shares its deadline.
func (w *Worker) send(requestCtx, ctx context.Context, generation string, pending []graph.ChunkVectorInput) (bool, error) {
	if requestCtx.Err() != nil {
		return true, ctx.Err()
	}
	var items []graph.ChunkVectorInput
	var results []embed.ChunkEntry
	var requestErr error
	changed, err := w.store.DispatchChunkVectors(requestCtx, generation, w.owner, pending, func(approved []graph.ChunkVectorInput, handoff func()) {
		items = approved
		texts := make([]string, len(approved))
		for i, item := range approved {
			texts[i] = item.Text
		}
		results, requestErr = w.batch.EmbedChunkBatch(requestCtx, texts, handoff)
	})
	for _, doc := range changed {
		if w.metrics != nil {
			w.metrics.ChunkVectorPossibleUnapprovedDispatch()
		}
		slog.WarnContext(ctx, "chunk vectors: possible unapproved dispatch", "doc_id", doc)
	}
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	if requestCtx.Err() != nil {
		w.recordBatch(len(items), 0)
		return true, nil
	}
	if err != nil || len(items) == 0 {
		return false, err
	}
	if errors.Is(requestErr, embed.ErrInputRejected) {
		if len(items) == 1 {
			results = []embed.ChunkEntry{{Permanent: true}}
			requestErr = nil
		} else {
			w.recordBatch(len(items), 0)
			mid := len(items) / 2
			transient, err := w.send(requestCtx, ctx, generation, items[:mid])
			if transient || err != nil {
				return transient, err
			}
			return w.send(requestCtx, ctx, generation, items[mid:])
		}
	}
	if requestErr != nil || len(results) != len(items) {
		w.recordBatch(len(items), 0)
		return true, nil
	}

	writes := make([]graph.ChunkVectorResult, 0, len(items))
	var failed, tokens int
	var transient bool
	for i, result := range results {
		item := items[i]
		switch {
		case result.Permanent:
			writes = append(writes, graph.ChunkVectorResult{ChunkVectorInput: item, PermanentFailure: true})
			failed++
		case !result.Transient && len(result.Vector) != 0:
			writes = append(writes, graph.ChunkVectorResult{ChunkVectorInput: item, Vector: result.Vector})
			tokens += (len(item.Text) + 3) / 4
		default:
			transient = true
			failed++
		}
	}
	w.recordBatch(failed, tokens)
	if len(writes) != 0 {
		_, err = w.store.CommitChunkVectors(ctx, generation, writes)
	}
	return transient, err
}

func (w *Worker) recordBatch(failed, tokens int) {
	if w.metrics != nil {
		w.metrics.ChunkVectorBatch(failed, tokens)
	}
}

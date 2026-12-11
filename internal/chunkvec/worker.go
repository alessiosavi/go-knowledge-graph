package chunkvec

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/alessiosavi/GoGPUtils/retry"
	"github.com/alessiosavi/go-knowledge-graph/internal/embed"
	"github.com/alessiosavi/go-knowledge-graph/internal/graph"
)

type store interface {
	ChunkVectorState(context.Context) (graph.ChunkVectorState, error)
	PendingChunkVectors(context.Context, string, string, int) ([]graph.ChunkVectorInput, error)
	AdmitChunkVectorBatch(context.Context, int) error
	ApprovedChunkVectorInputs(context.Context, string, []graph.ChunkVectorInput) ([]graph.ChunkVectorInput, error)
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
	store        store
	batch        embed.ChunkBatcher
	metrics      metrics
	ingestBusy   func() bool
	cursor       string
	nextBusyStep time.Time
	nextPoll     time.Time
	idleDelay    time.Duration
	retryAt      time.Time
	failures     int
	workingMax   int
	successSteps int
}

func NewWorker(st store, batch embed.ChunkBatcher, obs metrics, ingestBusy func() bool) *Worker {
	return &Worker{store: st, batch: batch, metrics: obs, ingestBusy: ingestBusy}
}

const (
	busyStepInterval = 5 * time.Second
	maxIdleDelay     = time.Minute
	maxSplitRequests = 6
)

var outageBackoff = retry.Backoff{Base: 5 * time.Second, Max: 15 * time.Minute}

// Run paces backfill and reports coverage until the serving process stops.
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

func (w *Worker) step(parent context.Context, now time.Time) (err error) {
	defer func() {
		if err != nil {
			w.successSteps = 0
		}
	}()
	if now.Before(w.retryAt) || now.Before(w.nextPoll) {
		return nil
	}
	ctx, cancel := context.WithTimeout(parent, 30*time.Second)
	defer cancel()
	state, err := w.store.ChunkVectorState(ctx)
	if err != nil || state.TargetGeneration == "" || now.Before(state.RetryAt) {
		return err
	}
	busy := w.ingestBusy != nil && w.ingestBusy()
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
		return w.processPending(ctx, parent, now, state, busy)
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

func (w *Worker) processPending(ctx, parent context.Context, now time.Time, state graph.ChunkVectorState, busy bool) error {
	limits := w.batch.ChunkBatchLimits()
	if err := limits.ValidatePrefix(); err != nil {
		return err
	}
	count := limits.Inputs
	if w.workingMax != 0 {
		count = min(count, w.workingMax)
	}
	if busy {
		count = 1
	}
	generation := state.TargetGeneration
	pending, err := w.store.PendingChunkVectors(ctx, generation, w.cursor, count)
	if err == nil && len(pending) == 0 && w.cursor != "" {
		w.cursor = ""
		pending, err = w.store.PendingChunkVectors(ctx, generation, w.cursor, count)
	}
	if err != nil {
		return err
	}
	if len(pending) == 0 {
		if state.Phase == graph.ChunkVectorBackfilling {
			stats, err := w.coverage(ctx, generation)
			if err != nil {
				return err
			}
			if stats.Validated() {
				return w.store.AdvanceChunkVectorPhase(ctx, generation, state.Phase, graph.ChunkVectorValidating)
			}
		}
		w.idleDelay = min(max(time.Second, 2*w.idleDelay), maxIdleDelay)
		w.nextPoll = now.Add(w.idleDelay)
		return nil
	}
	w.idleDelay, w.nextPoll = 0, time.Time{}
	bytes := 0
	for i, item := range pending {
		bytes += len(item.Text)
		if bytes > limits.RequestBytes {
			pending = pending[:i]
			break
		}
	}
	if err := w.store.AdmitChunkVectorBatch(ctx, len(pending)); err != nil {
		return err
	}
	return w.sendAndCommit(ctx, parent, state, pending, limits.Inputs)
}

type batchOutcome struct {
	writes         []graph.ChunkVectorResult
	dispatched     bool
	failedAt       time.Time
	retryUntil     time.Time
	splitAt        time.Time
	largestSuccess int
}

func (w *Worker) sendAndCommit(ctx, parent context.Context, state graph.ChunkVectorState, pending []graph.ChunkVectorInput, adapterMax int) error {
	requestCtx, cancel := context.WithTimeout(ctx, 25*time.Second)
	outcome, sendErr := w.send(requestCtx, state.TargetGeneration, pending)
	cancel()
	generation := state.TargetGeneration
	var backoffErr, commitErr error
	switch {
	case !outcome.failedAt.IsZero():
		w.failures = min(8, max(0, w.failures, state.TransientFailures)) + 1
		w.retryAt = outcome.failedAt.Add(outageBackoff.Delay(w.failures))
		if outcome.retryUntil.After(w.retryAt) {
			w.retryAt = outcome.retryUntil
		}
		slog.WarnContext(parent, "chunk vectors: embedding backed off", "retry_in", time.Until(w.retryAt))
		persistCtx, cancel := context.WithTimeout(parent, 350*time.Millisecond)
		backoffErr = w.store.RecordChunkVectorBackoff(persistCtx, generation, w.retryAt, w.failures)
		cancel()
	case ctx.Err() == nil && outcome.dispatched && sendErr == nil && (w.failures != 0 || state.TransientFailures != 0):
		w.retryAt, w.failures = time.Time{}, 0
		backoffErr = w.store.RecordChunkVectorBackoff(ctx, generation, time.Time{}, 0)
	}
	if ctx.Err() == nil && len(outcome.writes) > 0 {
		_, commitErr = w.store.CommitChunkVectors(ctx, generation, outcome.writes)
	}
	err := errors.Join(sendErr, backoffErr, commitErr, ctx.Err())
	switch {
	case !outcome.splitAt.IsZero():
		w.successSteps = 0
		if outcome.largestSuccess > 0 {
			w.workingMax = outcome.largestSuccess
		}
	case !outcome.failedAt.IsZero() || err != nil:
		w.successSteps = 0
	case outcome.dispatched && w.workingMax > 0 && w.workingMax < adapterMax:
		w.successSteps++
		if w.successSteps == 10 {
			w.workingMax = min(adapterMax, 2*w.workingMax)
			w.successSteps = 0
		}
	}
	return err
}

// send probes the smaller half first so it can find a usable size within
// the request cap. All probes share the original request deadline.
func (w *Worker) send(ctx context.Context, generation string, pending []graph.ChunkVectorInput) (batchOutcome, error) {
	stack := [][]graph.ChunkVectorInput{pending}
	var outcome batchOutcome
	var singletonRejections []graph.ChunkVectorResult
	var answeredEntries bool
	var sendErr error
	calls := 0
	for len(stack) > 0 && calls <= maxSplitRequests {
		last := len(stack) - 1
		claims := stack[last]
		stack = stack[:last]
		items, err := w.store.ApprovedChunkVectorInputs(ctx, generation, claims)
		if err != nil || ctx.Err() != nil {
			if outcome.dispatched && ctx.Err() != nil {
				outcome.failedAt = time.Now()
			}
			sendErr = errors.Join(err, ctx.Err())
			break
		}
		if len(items) == 0 {
			break
		}
		texts := make([]string, len(items))
		for i, item := range items {
			texts[i] = item.Text
		}
		if err := ctx.Err(); err != nil {
			if outcome.dispatched {
				outcome.failedAt = time.Now()
			}
			sendErr = err
			break
		}
		calls++
		outcome.dispatched = true
		results, err := w.batch.EmbedChunkBatch(ctx, texts)
		respondedAt := time.Now()
		var timed interface{ ResponseTime() time.Time }
		if errors.As(err, &timed) && !timed.ResponseTime().IsZero() {
			respondedAt = timed.ResponseTime()
		}
		var hint interface{ RetryDelay() time.Duration }
		if errors.As(err, &hint) && hint.RetryDelay() > 0 {
			outcome.retryUntil = respondedAt.Add(hint.RetryDelay())
		}
		w.cursor = max(w.cursor, items[len(items)-1].ID)
		if len(results) != len(items) || ctx.Err() != nil {
			w.recordBatch(len(items), 0)
			if !outcome.retryUntil.IsZero() || !errors.Is(err, embed.ErrInputRejected) || ctx.Err() != nil {
				outcome.failedAt = respondedAt
				break
			}
			if len(items) > 1 {
				outcome.splitAt = respondedAt
				mid := len(items) / 2
				stack = append(stack, items[mid:], items[:mid])
			} else {
				outcome.failedAt = respondedAt
				singletonRejections = append(singletonRejections, graph.ChunkVectorResult{
					ChunkVectorInput: items[0], PermanentFailure: true,
				})
				answeredEntries = answeredEntries || calls == 1
			}
			continue
		}
		if err != nil {
			outcome.failedAt = respondedAt
		}
		var failed, tokens int
		var incomplete bool
		for i, result := range results {
			item := items[i]
			switch {
			case result.Permanent:
				answeredEntries = true
				outcome.writes = append(outcome.writes, graph.ChunkVectorResult{ChunkVectorInput: item, PermanentFailure: true})
				failed++
			case !result.Transient && len(result.Vector) != 0:
				answeredEntries = true
				outcome.writes = append(outcome.writes, graph.ChunkVectorResult{ChunkVectorInput: item, Vector: result.Vector})
				tokens += (len(item.Text) + 3) / 4
			default:
				outcome.failedAt = respondedAt
				incomplete = true
				failed++
			}
		}
		w.recordBatch(failed, tokens)
		if err == nil && !incomplete {
			outcome.largestSuccess = max(outcome.largestSuccess, len(items))
		}
		if err != nil {
			break
		}
	}
	// A rejected probe is evidence only when the step independently sent a
	// singleton or the service provided an item-specific result on another probe.
	if answeredEntries {
		outcome.writes = append(outcome.writes, singletonRejections...)
	}
	if outcome.failedAt.IsZero() && (len(stack) > 0 || outcome.largestSuccess == 0) {
		outcome.failedAt = outcome.splitAt
	}
	return outcome, sendErr
}

func (w *Worker) recordBatch(failed, tokens int) {
	if w.metrics != nil {
		w.metrics.ChunkVectorBatch(failed, tokens)
	}
}

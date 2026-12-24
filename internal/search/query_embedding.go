package search

import (
	"context"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"
)

// QueryEmbedding starts one bounded provider call when an eligible leg needs it.
type QueryEmbedding struct {
	parent   context.Context
	provider context.Context
	emb      QueryEmbedder
	query    string
	once     sync.Once
	started  atomic.Bool
	done     chan struct{}
	vec      []float64
	err      error
	timeout  time.Duration
}

type evalQueryEmbeddingJoinKey struct{}

// WithEvalQueryEmbeddingJoin lets evaluation drain query attempts before
// moving on from a tool, even if an individual search leg timed out.
func WithEvalQueryEmbeddingJoin(ctx context.Context) context.Context {
	return context.WithValue(ctx, evalQueryEmbeddingJoinKey{}, true)
}

// JoinEval drains a started query attempt within its original provider
// budget and the remaining search deadline.
func (f *QueryEmbedding) JoinEval(ctx context.Context) {
	if f == nil || ctx.Value(evalQueryEmbeddingJoinKey{}) == nil || f.provider == nil {
		return
	}
	deadline, ok := f.provider.Deadline()
	if !ok {
		deadline = time.Now().Add(queryProviderTimeout)
	}
	timer := time.NewTimer(time.Until(deadline))
	defer timer.Stop()
	select {
	case <-f.done:
	case <-ctx.Done():
	case <-timer.C:
	}
}

const queryProviderTimeout = 1500 * time.Millisecond

func NewQueryEmbedding(ctx context.Context, emb QueryEmbedder, query string) *QueryEmbedding {
	return newQueryEmbedding(ctx, emb, query, queryProviderTimeout)
}

func newQueryEmbedding(ctx context.Context, emb QueryEmbedder, query string, timeout time.Duration) *QueryEmbedding {
	return &QueryEmbedding{parent: ctx, emb: emb, query: query, done: make(chan struct{}), timeout: timeout}
}

func (f *QueryEmbedding) start() {
	f.once.Do(func() {
		f.started.Store(true)
		var ctx context.Context
		var cancel context.CancelFunc
		if f.timeout == 0 {
			ctx, cancel = context.WithCancel(f.parent)
		} else {
			ctx, cancel = context.WithTimeout(f.parent, f.timeout)
		}
		f.provider = ctx
		go func() {
			defer cancel()
			defer close(f.done)
			if f.err = ctx.Err(); f.err != nil {
				return
			}
			f.vec, f.err = f.emb.EmbedQuery(ctx, f.query)
			if ctx.Err() != nil {
				f.vec, f.err = nil, ctx.Err()
				slog.DebugContext(ctx, "search: embedding exceeded its share of the read budget")
			} else if f.err != nil {
				slog.WarnContext(ctx, "search: embedding failed", "err", f.err)
			}
		}()
	})
}

func (f *QueryEmbedding) Space() string { return embeddingSpace(f.emb) }

func (f *QueryEmbedding) EmbedQuery(ctx context.Context, _ string) ([]float64, error) {
	return f.Wait(ctx)
}

// Started reports whether a search leg has already asked for the embedding.
func (f *QueryEmbedding) Started() bool { return f.started.Load() }

// WaitWithinVectorBudget uses the entity leg's share of the read deadline.
func (f *QueryEmbedding) WaitWithinVectorBudget(ctx context.Context) ([]float64, error) {
	waitCtx, cancel := vectorBudget(ctx, 0)
	defer cancel()
	return f.Wait(waitCtx)
}

// Wait allows each leg to stop waiting without canceling the other waiters.
func (f *QueryEmbedding) Wait(ctx context.Context) ([]float64, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	f.start()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-f.done:
	case <-f.provider.Done():
		select {
		case <-f.done:
		default:
			return nil, f.provider.Err()
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return f.vec, f.err
}

func embeddingSpace(emb QueryEmbedder) string {
	if spaced, ok := emb.(interface{ Space() string }); ok {
		return spaced.Space()
	}
	return ""
}

func vectorReadContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return vectorBudget(ctx, 350*time.Millisecond)
}

func vectorBudget(ctx context.Context, maximum time.Duration) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, vectorTimeout(ctx, maximum))
}

func vectorTimeout(ctx context.Context, maximum time.Duration) time.Duration {
	if deadline, ok := ctx.Deadline(); ok {
		half := time.Until(deadline) / 2
		if maximum == 0 {
			return half
		}
		return min(maximum, half)
	}
	if maximum == 0 {
		return queryProviderTimeout
	}
	return maximum
}

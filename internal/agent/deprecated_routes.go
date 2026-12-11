package agent

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/alessiosavi/go-knowledge-graph/internal/graph"
)

const (
	deprecatedStreamRoute = "/v1/agent/ask/stream"
	deprecatedAnswerRoute = "/v1/agent/answer"
	deprecatedRouteIO     = time.Second
	deprecatedRouteDrain  = 2 * deprecatedRouteIO
)

type deprecatedRouteStore interface {
	AddDeprecatedRouteCalls(context.Context, string, graph.DeprecatedRouteUsage) error
	DeprecatedRoutes(context.Context, []string) (map[string]graph.DeprecatedRouteUsage, error)
}

type deprecatedRouteRecorder struct {
	store   deprecatedRouteStore
	now     func() time.Time
	mu      sync.Mutex
	batches map[string]*deprecatedRouteBatch
	closing bool
}

type deprecatedRouteBatch struct {
	pending   graph.DeprecatedRouteUsage
	timer     *time.Timer
	writing   chan struct{}
	nextWrite time.Time
}

// SetDeprecatedRouteStore enables usage recording for the mounted HTTP API.
// In-process evaluation and MCP entry points do not attach the recorder.
func (s *Server) SetDeprecatedRouteStore(store *graph.Store) {
	if store != nil {
		s.deprecatedRoutes = newDeprecatedRouteRecorder(store, time.Now)
	}
}

func newDeprecatedRouteRecorder(store deprecatedRouteStore, now func() time.Time) *deprecatedRouteRecorder {
	return &deprecatedRouteRecorder{store: store, now: now, batches: make(map[string]*deprecatedRouteBatch)}
}

func (d *deprecatedRouteRecorder) record(route string) {
	if d == nil {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closing {
		return
	}
	batch := d.batches[route]
	if batch == nil {
		batch = &deprecatedRouteBatch{}
		d.batches[route] = batch
	}
	now := d.now()
	batch.pending.Count++
	if now.After(batch.pending.LastCallAt) {
		batch.pending.LastCallAt = now.UTC()
	}
	d.schedule(route, batch, now)
}

// schedule runs under mu and keeps one timer or write per route. The timer
// persists a final burst even when no requests arrive after the cooldown.
func (d *deprecatedRouteRecorder) schedule(route string, batch *deprecatedRouteBatch, now time.Time) {
	if d.closing || batch.timer != nil || batch.writing != nil || batch.pending.Count == 0 {
		return
	}
	batch.timer = time.AfterFunc(batch.nextWrite.Sub(now), func() {
		d.writeScheduled(route, batch)
	})
}

func (d *deprecatedRouteRecorder) writeScheduled(route string, batch *deprecatedRouteBatch) {
	d.mu.Lock()
	if d.closing {
		d.mu.Unlock()
		return
	}
	pending := batch.pending
	batch.pending = graph.DeprecatedRouteUsage{}
	batch.timer = nil
	done := make(chan struct{})
	batch.writing = done
	d.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), deprecatedRouteIO)
	err := d.store.AddDeprecatedRouteCalls(ctx, route, pending)
	cancel()
	if err != nil {
		slog.Warn("agent: record deprecated route usage", "route", route, "err", err)
	}

	d.mu.Lock()
	defer d.mu.Unlock()
	if err != nil {
		batch.pending.Count += pending.Count
		if pending.LastCallAt.After(batch.pending.LastCallAt) {
			batch.pending.LastCallAt = pending.LastCallAt
		}
	}
	now := d.now()
	batch.nextWrite = now.Add(time.Minute)
	batch.writing = nil
	close(done)
	d.schedule(route, batch, now)
}

// FlushDeprecatedRoutes drains usage after HTTP shutdown and before the store closes.
func (s *Server) FlushDeprecatedRoutes() {
	d := s.deprecatedRoutes
	if d == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), deprecatedRouteDrain)
	defer cancel()

	var flushed sync.WaitGroup
	d.mu.Lock()
	if d.closing {
		d.mu.Unlock()
		return
	}
	d.closing = true
	for route, batch := range d.batches {
		if batch.timer != nil {
			batch.timer.Stop()
			batch.timer = nil
		}
		writing := batch.writing
		flushed.Go(func() {
			d.flushRoute(ctx, route, batch, writing)
		})
	}
	d.mu.Unlock()
	flushed.Wait()
}

func (d *deprecatedRouteRecorder) flushRoute(ctx context.Context, route string, batch *deprecatedRouteBatch, writing <-chan struct{}) {
	if writing != nil {
		// A failed in-flight write rejoins the pending batch before it signals.
		select {
		case <-writing:
		case <-ctx.Done():
			slog.Warn("agent: flush deprecated route usage", "route", route, "err", ctx.Err())
			return
		}
	}
	d.mu.Lock()
	pending := batch.pending
	d.mu.Unlock()
	if pending.Count == 0 {
		return
	}
	if err := d.store.AddDeprecatedRouteCalls(ctx, route, pending); err != nil {
		slog.Warn("agent: flush deprecated route usage", "route", route, "err", err)
		return
	}
	d.mu.Lock()
	batch.pending = graph.DeprecatedRouteUsage{}
	d.mu.Unlock()
}

func (d *deprecatedRouteRecorder) status(ctx context.Context) (map[string]graph.DeprecatedRouteUsage, error) {
	if d == nil {
		return map[string]graph.DeprecatedRouteUsage{}, nil
	}
	ctx, cancel := context.WithTimeout(ctx, deprecatedRouteIO)
	defer cancel()
	routes, err := d.store.DeprecatedRoutes(ctx, []string{deprecatedStreamRoute, deprecatedAnswerRoute})
	if err != nil {
		slog.WarnContext(ctx, "agent: read deprecated route usage", "err", err)
		return nil, err
	}
	return routes, nil
}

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
}

type deprecatedRouteBatch struct {
	pending   graph.DeprecatedRouteUsage
	scheduled bool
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
	if batch.scheduled || batch.pending.Count == 0 {
		return
	}
	batch.scheduled = true
	time.AfterFunc(batch.nextWrite.Sub(now), func() {
		d.mu.Lock()
		pending := batch.pending
		batch.pending = graph.DeprecatedRouteUsage{}
		d.mu.Unlock()

		ctx, cancel := context.WithTimeout(context.Background(), deprecatedRouteIO)
		err := d.store.AddDeprecatedRouteCalls(ctx, route, pending)
		cancel()
		if err != nil {
			slog.Warn("agent: record deprecated route usage", "route", route, "err", err)
		}

		d.mu.Lock()
		defer d.mu.Unlock()
		now := d.now()
		batch.nextWrite = now.Add(time.Minute)
		batch.scheduled = false
		d.schedule(route, batch, now)
	})
}

func (d *deprecatedRouteRecorder) status(ctx context.Context) map[string]graph.DeprecatedRouteUsage {
	if d != nil {
		ctx, cancel := context.WithTimeout(ctx, deprecatedRouteIO)
		defer cancel()
		routes, err := d.store.DeprecatedRoutes(ctx, []string{deprecatedStreamRoute, deprecatedAnswerRoute})
		if err == nil {
			return routes
		}
		slog.WarnContext(ctx, "agent: read deprecated route usage", "err", err)
	}
	return map[string]graph.DeprecatedRouteUsage{}
}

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

// deprecatedRouteRecorder tracks whether a legacy route has gone seven days
// without a recorded call. With a healthy store, last_call_at can lag the latest
// completed call by about a minute. The count is approximate because shutdown
// can discard pending calls and a lost store acknowledgement can cause a batch
// to be counted again on retry.
type deprecatedRouteRecorder struct {
	store  deprecatedRouteStore
	now    func() time.Time
	mu     sync.Mutex
	routes map[string]*deprecatedRouteState
}

type deprecatedRouteState struct {
	pending   graph.DeprecatedRouteUsage
	lastWrite time.Time
	writing   bool
}

func (s *deprecatedRouteState) add(batch graph.DeprecatedRouteUsage) {
	s.pending.Count += batch.Count
	if batch.LastCallAt.After(s.pending.LastCallAt) {
		s.pending.LastCallAt = batch.LastCallAt
	}
}

// SetDeprecatedRouteStore enables usage recording for the mounted HTTP API.
// In-process evaluation and MCP entry points do not attach the recorder.
func (s *Server) SetDeprecatedRouteStore(store *graph.Store) {
	if store != nil {
		s.deprecatedRoutes = newDeprecatedRouteRecorder(store, time.Now)
	}
}

func newDeprecatedRouteRecorder(store deprecatedRouteStore, now func() time.Time) *deprecatedRouteRecorder {
	return &deprecatedRouteRecorder{store: store, now: now, routes: make(map[string]*deprecatedRouteState)}
}

func (d *deprecatedRouteRecorder) record(route string) {
	if d == nil {
		return
	}
	d.mu.Lock()
	state := d.routes[route]
	if state == nil {
		state = &deprecatedRouteState{}
		d.routes[route] = state
	}
	now := d.now()
	state.add(graph.DeprecatedRouteUsage{Count: 1, LastCallAt: now.UTC()})
	if state.writing || (!state.lastWrite.IsZero() && now.Sub(state.lastWrite) < time.Minute) {
		d.mu.Unlock()
		return
	}
	pending := state.pending
	state.pending = graph.DeprecatedRouteUsage{}
	state.writing = true
	d.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), deprecatedRouteIO)
	err := d.store.AddDeprecatedRouteCalls(ctx, route, pending)
	cancel()

	d.mu.Lock()
	state.writing = false
	if err == nil {
		state.lastWrite = d.now()
		d.mu.Unlock()
		return
	}
	state.add(pending)
	d.mu.Unlock()
	slog.Warn("agent: record deprecated route usage", "route", route, "err", err)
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

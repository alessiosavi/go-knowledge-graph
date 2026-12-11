package agent

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/alessiosavi/go-knowledge-graph/internal/config"
	"github.com/alessiosavi/go-knowledge-graph/internal/graph"
)

type routeUsageStore struct {
	mu       sync.Mutex
	usage    map[string]graph.DeprecatedRouteUsage
	attempts map[string]int
	fail     bool
}

func (s *routeUsageStore) AddDeprecatedRouteCalls(_ context.Context, route string, batch graph.DeprecatedRouteUsage) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.attempts[route]++
	if s.fail {
		return errors.New("simulated write failure")
	}
	last := s.usage[route]
	batch.Count += last.Count
	if last.LastCallAt.After(batch.LastCallAt) {
		batch.LastCallAt = last.LastCallAt
	}
	s.usage[route] = batch
	return nil
}

func (s *routeUsageStore) DeprecatedRoutes(_ context.Context, routes []string) (map[string]graph.DeprecatedRouteUsage, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[string]graph.DeprecatedRouteUsage)
	for _, route := range routes {
		if usage, ok := s.usage[route]; ok {
			out[route] = usage
		}
	}
	return out, nil
}

func TestDeprecatedRouteRecording(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := &routeUsageStore{
			usage:    make(map[string]graph.DeprecatedRouteUsage),
			attempts: make(map[string]int),
		}
		anchor := time.Now()
		base := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
		clock := func() time.Time { return base.Add(time.Since(anchor)) }
		server := NewServer(config.Config{}, nil, nil)
		server.deprecatedRoutes = newDeprecatedRouteRecorder(store, clock)
		const stream = "/v1/agent/ask/stream"
		const answer = "/v1/agent/answer"
		hit := func(route string, handler http.Handler) {
			t.Helper()
			rr := doReq(t, handler, http.MethodPost, route, `{}`, nil)
			if rr.Code != http.StatusNotImplemented {
				t.Fatalf("%s returned %d, want disabled-agent 501", route, rr.Code)
			}
		}
		status := func(handler http.Handler, route string, want graph.DeprecatedRouteUsage) {
			t.Helper()
			rr := doReq(t, handler, http.MethodGet, "/v1/agent/status", "", nil)
			var body struct {
				DeprecatedRoutes map[string]graph.DeprecatedRouteUsage `json:"deprecated_routes"`
			}
			if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
				t.Fatal(err)
			}
			if got := body.DeprecatedRoutes[route]; got != want {
				t.Errorf("status for %s = %+v, want %+v", route, got, want)
			}
		}
		hit(stream, server.StreamHandler())
		synctest.Wait()
		status(server.StatusHandler(), stream, graph.DeprecatedRouteUsage{LastCallAt: base, Count: 1})

		time.Sleep(10 * time.Second)
		hit(stream, server.StreamHandler())
		hit(answer, server.AnswerHandler())
		synctest.Wait()
		status(server.StatusHandler(), stream, graph.DeprecatedRouteUsage{LastCallAt: base, Count: 1})
		status(server.StatusHandler(), answer, graph.DeprecatedRouteUsage{LastCallAt: clock(), Count: 1})

		time.Sleep(49 * time.Second)
		lastStreamCall := clock()
		hit(stream, server.StreamHandler())
		synctest.Wait()
		if store.attempts[stream] != 1 || store.attempts[answer] != 1 {
			t.Fatalf("early writes: %v", store.attempts)
		}
		time.Sleep(time.Second)
		synctest.Wait()
		if store.attempts[stream] != 2 || store.attempts[answer] != 1 {
			t.Fatalf("writes after first minute: %v", store.attempts)
		}

		reopened := NewServer(config.Config{}, nil, nil)
		reopened.deprecatedRoutes = newDeprecatedRouteRecorder(store, clock)
		status(reopened.StatusHandler(), stream, graph.DeprecatedRouteUsage{LastCallAt: lastStreamCall, Count: 3})

		store.fail = true
		hit(answer, server.AnswerHandler())
		time.Sleep(10 * time.Second)
		synctest.Wait()
		if store.attempts[answer] != 2 {
			t.Fatalf("expected one failed persistence attempt: %v", store.attempts)
		}
		status(server.StatusHandler(), answer, graph.DeprecatedRouteUsage{LastCallAt: base.Add(10 * time.Second), Count: 1})
	})
}

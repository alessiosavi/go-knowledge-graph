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
	readErr  error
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
	if s.readErr != nil {
		return nil, s.readErr
	}
	out := make(map[string]graph.DeprecatedRouteUsage)
	for _, route := range routes {
		if usage, ok := s.usage[route]; ok {
			out[route] = usage
		}
	}
	return out, nil
}

func (s *routeUsageStore) attemptCount(route string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.attempts[route]
}

func TestDeprecatedRouteWriteRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		route := deprecatedStreamRoute
		anchor := time.Now()
		base := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
		clock := func() time.Time { return base.Add(time.Since(anchor)) }
		store := &routeUsageStore{
			usage:    map[string]graph.DeprecatedRouteUsage{route: {LastCallAt: base.Add(-8 * 24 * time.Hour), Count: 1}},
			attempts: make(map[string]int),
			fail:     true,
		}
		recorder := newDeprecatedRouteRecorder(store, clock)
		recorder.record(route)
		synctest.Wait()
		store.mu.Lock()
		firstAttempts := store.attempts[route]
		store.fail = false
		store.mu.Unlock()
		if firstAttempts != 1 {
			t.Fatalf("first attempts = %d, want 1", firstAttempts)
		}

		time.Sleep(59 * time.Second)
		synctest.Wait()
		if earlyAttempts := store.attemptCount(route); earlyAttempts != 1 {
			t.Fatalf("attempts before cooldown = %d, want 1", earlyAttempts)
		}
		time.Sleep(time.Second)
		synctest.Wait()
		usage, err := store.DeprecatedRoutes(t.Context(), []string{route})
		want := graph.DeprecatedRouteUsage{LastCallAt: base, Count: 2}
		if err != nil || usage[route] != want {
			t.Fatalf("usage after recovery = %+v, %v, want %+v", usage[route], err, want)
		}
	})
}

func TestDeprecatedRouteShutdownFlush(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := &routeUsageStore{
			usage:    make(map[string]graph.DeprecatedRouteUsage),
			attempts: make(map[string]int),
		}
		server := NewServer(config.Config{}, nil, nil)
		server.deprecatedRoutes = newDeprecatedRouteRecorder(store, time.Now)
		routes := []string{deprecatedStreamRoute, deprecatedAnswerRoute}
		for _, route := range routes {
			server.deprecatedRoutes.record(route)
		}
		synctest.Wait()
		time.Sleep(30 * time.Second)
		latest := time.Now().UTC()
		for _, route := range routes {
			server.deprecatedRoutes.record(route)
		}
		synctest.Wait()

		server.FlushDeprecatedRoutes()
		usage, err := store.DeprecatedRoutes(t.Context(), routes)
		if err != nil {
			t.Fatal(err)
		}
		for _, route := range routes {
			want := graph.DeprecatedRouteUsage{LastCallAt: latest, Count: 2}
			if usage[route] != want {
				t.Errorf("%s usage after shutdown = %+v, want %+v", route, usage[route], want)
			}
		}
		time.Sleep(time.Minute)
		synctest.Wait()
		for _, route := range routes {
			if got := store.attemptCount(route); got != 2 {
				t.Errorf("%s attempts after shutdown = %d, want 2", route, got)
			}
		}
	})
}

func TestDeprecatedRouteStatusReadFailure(t *testing.T) {
	store := &routeUsageStore{}
	server := NewServer(config.Config{}, nil, nil)
	server.deprecatedRoutes = newDeprecatedRouteRecorder(store, time.Now)
	handler := server.StatusHandler()
	for _, tc := range []struct {
		name       string
		readErr    error
		wantRoutes string
		wantError  string
	}{
		{name: "empty", wantRoutes: "{}"},
		{name: "failed", readErr: errors.New("simulated read failure"), wantRoutes: "null", wantError: "unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store.mu.Lock()
			store.readErr = tc.readErr
			store.mu.Unlock()
			rr := doReq(t, handler, http.MethodGet, "/v1/agent/status", "", nil)
			var body struct {
				Routes json.RawMessage `json:"deprecated_routes"`
				Error  string          `json:"deprecated_routes_error"`
			}
			if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
				t.Fatal(err)
			}
			if rr.Code != http.StatusOK || string(body.Routes) != tc.wantRoutes || body.Error != tc.wantError {
				t.Errorf("status = %d, body = %s", rr.Code, rr.Body)
			}
		})
	}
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
		if streamWrites, answerWrites := store.attemptCount(stream), store.attemptCount(answer); streamWrites != 1 || answerWrites != 1 {
			t.Fatalf("early writes: stream=%d answer=%d", streamWrites, answerWrites)
		}
		time.Sleep(time.Second)
		synctest.Wait()
		if streamWrites, answerWrites := store.attemptCount(stream), store.attemptCount(answer); streamWrites != 2 || answerWrites != 1 {
			t.Fatalf("writes after first minute: stream=%d answer=%d", streamWrites, answerWrites)
		}

		reopened := NewServer(config.Config{}, nil, nil)
		reopened.deprecatedRoutes = newDeprecatedRouteRecorder(store, clock)
		status(reopened.StatusHandler(), stream, graph.DeprecatedRouteUsage{LastCallAt: lastStreamCall, Count: 3})

	})
}

package agent

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sync"
	"sync/atomic"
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

		time.Sleep(time.Second)
		recorder.record(route)
		synctest.Wait()
		usage, err := store.DeprecatedRoutes(t.Context(), []string{route})
		want := graph.DeprecatedRouteUsage{LastCallAt: clock(), Count: 3}
		if err != nil || usage[route] != want {
			t.Fatalf("usage on the next call after failure = %+v, %v, want %+v", usage[route], err, want)
		}
	})
}

func TestDeprecatedRouteParallelRecording(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := &routeUsageStore{
			usage:    make(map[string]graph.DeprecatedRouteUsage),
			attempts: make(map[string]int),
		}
		recorder := newDeprecatedRouteRecorder(store, time.Now)
		const calls = 64
		var callers sync.WaitGroup
		for range calls {
			callers.Go(func() { recorder.record(deprecatedStreamRoute) })
		}
		callers.Wait()
		synctest.Wait()

		time.Sleep(time.Minute + time.Second)
		recorder.record(deprecatedStreamRoute)
		synctest.Wait()
		usage, err := store.DeprecatedRoutes(t.Context(), []string{deprecatedStreamRoute})
		if err != nil {
			t.Fatal(err)
		}
		want := graph.DeprecatedRouteUsage{LastCallAt: time.Now().UTC(), Count: calls + 1}
		if got := usage[deprecatedStreamRoute]; got != want {
			t.Fatalf("usage after parallel calls = %+v, want %+v", got, want)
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
		hit(stream, server.StreamHandler())
		synctest.Wait()
		if streamWrites, answerWrites := store.attemptCount(stream), store.attemptCount(answer); streamWrites != 1 || answerWrites != 1 {
			t.Fatalf("early writes: stream=%d answer=%d", streamWrites, answerWrites)
		}
		time.Sleep(2 * time.Second)
		synctest.Wait()
		if streamWrites := store.attemptCount(stream); streamWrites != 1 {
			t.Errorf("writes after a minute with no new request = %d, want 1", streamWrites)
		}
		lastStreamCall := clock()
		hit(stream, server.StreamHandler())
		synctest.Wait()
		if streamWrites, answerWrites := store.attemptCount(stream), store.attemptCount(answer); streamWrites != 2 || answerWrites != 1 {
			t.Fatalf("writes after first minute: stream=%d answer=%d", streamWrites, answerWrites)
		}

		reopened := NewServer(config.Config{}, nil, nil)
		reopened.deprecatedRoutes = newDeprecatedRouteRecorder(store, clock)
		status(reopened.StatusHandler(), stream, graph.DeprecatedRouteUsage{LastCallAt: lastStreamCall, Count: 4})
	})
}

type slowRouteUsageStore struct {
	routeUsageStore
	wrote chan struct{}
}

func (s *slowRouteUsageStore) AddDeprecatedRouteCalls(ctx context.Context, route string, batch graph.DeprecatedRouteUsage) error {
	time.Sleep(500 * time.Millisecond)
	defer close(s.wrote)
	return s.routeUsageStore.AddDeprecatedRouteCalls(ctx, route, batch)
}

func TestDeprecatedAnswerRecordDoesNotDelayResponse(t *testing.T) {
	s, _ := newAnswerHTTPServer(t, answerJourneyStore(), 1, contentReply("A lamp."))
	store := &slowRouteUsageStore{
		routeUsageStore: routeUsageStore{usage: map[string]graph.DeprecatedRouteUsage{}, attempts: map[string]int{}},
		wrote:           make(chan struct{}),
	}
	s.deprecatedRoutes = newDeprecatedRouteRecorder(store, time.Now)
	started := time.Now()
	if w := postAnswer(t, s, "{}"); w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d", w.Code)
	}
	if elapsed := time.Since(started); elapsed >= 250*time.Millisecond {
		t.Fatalf("ServeHTTP waited %s for the usage write", elapsed)
	}
	select {
	case <-store.wrote:
	case <-time.After(5 * time.Second):
		t.Fatal("usage write never landed")
	}
	if got := store.attemptCount(deprecatedAnswerRoute); got != 1 {
		t.Fatalf("write attempts = %d", got)
	}
}

type blockedRouteUsageStore struct {
	routeUsageStore
	entered atomic.Int32
	release chan struct{}
}

func (s *blockedRouteUsageStore) AddDeprecatedRouteCalls(ctx context.Context, route string, batch graph.DeprecatedRouteUsage) error {
	if route == deprecatedAnswerRoute {
		s.entered.Add(1)
		select {
		case <-s.release:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return s.routeUsageStore.AddDeprecatedRouteCalls(ctx, route, batch)
}

func TestDeprecatedAnswerBatchesCallsWhileWriteIsInFlight(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := &blockedRouteUsageStore{
			routeUsageStore: routeUsageStore{usage: map[string]graph.DeprecatedRouteUsage{}, attempts: map[string]int{}},
			release:         make(chan struct{}),
		}
		server := NewServer(config.Config{}, nil, nil)
		server.deprecatedRoutes = newDeprecatedRouteRecorder(store, time.Now)
		handler := server.AnswerHandler()
		hitAnswer := func() {
			t.Helper()
			if rr := doReq(t, handler, http.MethodPost, deprecatedAnswerRoute, `{}`, nil); rr.Code != http.StatusNotImplemented {
				t.Errorf("answer status = %d, want disabled-agent 501", rr.Code)
			}
		}
		const replies = 32
		for range replies {
			hitAnswer()
		}
		synctest.Wait()
		inFlight := store.entered.Load()
		if rr := doReq(t, server.StreamHandler(), http.MethodPost, deprecatedStreamRoute, `{}`, nil); rr.Code != http.StatusNotImplemented {
			t.Errorf("stream status = %d, want disabled-agent 501", rr.Code)
		}
		close(store.release)
		synctest.Wait()
		if inFlight != 1 {
			t.Fatalf("%d sequential /answer replies started %d concurrent writes, want 1", replies, inFlight)
		}
		if got := store.attemptCount(deprecatedStreamRoute); got != 1 {
			t.Errorf("stream write attempts during the blocked answer write = %d, want 1", got)
		}
		time.Sleep(time.Minute)
		hitAnswer()
		synctest.Wait()
		usage, err := store.DeprecatedRoutes(t.Context(), []string{deprecatedAnswerRoute})
		want := graph.DeprecatedRouteUsage{Count: replies + 1, LastCallAt: time.Now().UTC()}
		if got := usage[deprecatedAnswerRoute]; err != nil || got != want {
			t.Errorf("usage at the next eligible call = %+v, %v, want %+v", got, err, want)
		}
		if got := store.attemptCount(deprecatedAnswerRoute); got != 2 {
			t.Errorf("answer write attempts = %d, want 2", got)
		}
	})
}

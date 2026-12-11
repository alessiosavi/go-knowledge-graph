package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alessiosavi/go-knowledge-graph/internal/config"
	"github.com/alessiosavi/go-knowledge-graph/internal/graph"
	"github.com/alessiosavi/go-knowledge-graph/internal/obs"
)

type toolBatchSearchStore struct {
	graphStore
	search func(context.Context, string) ([]graph.EntitySearchRow, error)
}

func (s toolBatchSearchStore) EntityTextSearchIn(ctx context.Context, query string, _ graph.Scope, _ int) ([]graph.EntitySearchRow, error) {
	return s.search(ctx, query)
}

func TestToolBatchSerialParallelParity(t *testing.T) {
	for _, path := range []string{"native", "fallback"} {
		t.Run(path, func(t *testing.T) {
			type capture struct {
				requests   [][]byte
				logs       []byte
				answer     AskResponse
				evaluation EvalObservation
			}
			var serial capture
			for _, limit := range []string{"1", "4"} {
				t.Run(limit, func(t *testing.T) {
					t.Setenv("GKG_AGENT_PARALLEL_TOOLS", limit)
					cfg, err := config.Load("")
					if err != nil {
						t.Fatal(err)
					}

					const admitted = 5
					calls := make([]scriptedCall, admitted+1)
					planCalls := make([]map[string]any, len(calls))
					delays := make(map[string]time.Duration, admitted)
					for i, delay := range rand.Perm(len(calls)) {
						query := fmt.Sprintf("item%d", i)
						delays[query] = time.Duration(delay) * time.Millisecond
						args := fmt.Sprintf(`{"query":%q,"kind":"entity"}`, query)
						calls[i] = scriptedCall{query, "search", args}
						planCalls[i] = map[string]any{"name": "search", "arguments": json.RawMessage(args)}
					}
					replies := []stubResponse{toolCallsReply(calls...)}
					if path == "fallback" {
						plan, err := json.Marshal(map[string]any{"tool_calls": planCalls})
						if err != nil {
							t.Fatal(err)
						}
						replies = []stubResponse{{status: 400}, contentReply(string(plan))}
					}
					stub := newLLMStub(t, append(replies, contentReply("Finished"))...)
					cfg.Agent.BaseURL = stub.srv.URL
					cfg.Agent.Log = config.AgentLogFull
					cfg.Agent.MaxCallsPerStep = admitted
					cfg.Limits.ReadTimeoutMS = 2000
					s := NewServer(cfg, nil, nil)

					var started, active, peak atomic.Int32
					firstWave := make(chan struct{})
					secondReturned := make(chan struct{})
					completion := make(chan string, len(calls))
					s.store = toolBatchSearchStore{search: func(ctx context.Context, query string) ([]graph.EntitySearchRow, error) {
						n := active.Add(1)
						for old := peak.Load(); n > old && !peak.CompareAndSwap(old, n); old = peak.Load() {
						}
						if started.Add(1) == 4 {
							close(firstWave)
						}
						defer func() {
							active.Add(-1)
							completion <- query
							if query == "item1" {
								close(secondReturned)
							}
						}()
						if limit == "4" {
							select {
							case <-firstWave:
							case <-ctx.Done():
								return nil, ctx.Err()
							}
							if query == "item0" {
								select {
								case <-secondReturned:
								case <-ctx.Done():
									return nil, ctx.Err()
								}
							}
						}
						time.Sleep(delays[query])
						if query == "item1" {
							return nil, errors.New("simulated search failure")
						}
						return []graph.EntitySearchRow{{ID: query, Name: query}}, nil
					}}

					logs := captureAskLogs(t)
					var got capture
					ctx, _ := obs.StartAgentAsk(t.Context(), cfg, "ask")
					got.answer, err = s.ask(WithEvalObservation(ctx, &got.evaluation), "q")
					if err != nil {
						t.Fatal(err)
					}
					stub.srv.Close()
					got.requests = stub.requestBodies
					if n := started.Load(); n != admitted {
						t.Errorf("started = %d, want %d", n, admitted)
					}
					if want := int32(1); limit == "1" && peak.Load() != want {
						t.Errorf("serial peak = %d, want %d", peak.Load(), want)
					}
					if limit == "4" && peak.Load() != 4 {
						t.Errorf("parallel peak = %d, want 4", peak.Load())
					}
					close(completion)
					var positions = make(map[string]int, len(calls))
					for query := range completion {
						positions[query] = len(positions)
					}
					if limit == "4" && positions["item0"] <= positions["item1"] {
						t.Errorf("parallel completions = %v, want item1 before item0", positions)
					}
					records := logRecords(t, logs.String(), "agent tool call")
					if len(records) != len(calls) || len(got.answer.Evidence) != len(calls) || len(got.evaluation.Evidence) != len(calls) || len(got.evaluation.SearchLegs) != admitted {
						t.Fatalf("got %d logs, %d results, %d eval results and %d search-leg records", len(records), len(got.answer.Evidence), len(got.evaluation.Evidence), len(got.evaluation.SearchLegs))
					}
					for i, record := range records {
						wantLogFields(t, record, map[string]any{
							"call": float64(i + 1), "step": float64(1), "arguments": calls[i].args,
						})
						// Time, duration and the generated request ID vary across runs.
						delete(record, "time")
						delete(record, "duration_ms")
						delete(record, "ask_id")
					}
					got.logs, err = json.Marshal(records)
					if err != nil {
						t.Fatal(err)
					}
					if limit == "1" {
						serial = got
					} else if !reflect.DeepEqual(serial, got) {
						t.Errorf("serial and parallel differ (provider wire=%t, logs=%t, evidence=%t, eval=%t)",
							reflect.DeepEqual(serial.requests, got.requests), reflect.DeepEqual(serial.logs, got.logs),
							reflect.DeepEqual(serial.answer, got.answer), reflect.DeepEqual(serial.evaluation, got.evaluation))
					}
				})
			}
		})
	}
}

// Calls still waiting for a worker slot must not start after the ask is canceled.
func TestToolBatchCanceledDoesNotStartQueuedCalls(t *testing.T) {
	const workers = 4
	const total = 8
	var cfg config.Config
	cfg.Agent.ParallelTools = workers
	cfg.Agent.MaxCallsPerStep = total
	cfg.Limits.ReadTimeoutMS = 3000
	s := NewServer(cfg, nil, nil)
	firstWave := make(chan struct{})
	var started, active, enteredCanceled atomic.Int32
	s.store = toolBatchSearchStore{search: func(ctx context.Context, _ string) ([]graph.EntitySearchRow, error) {
		if ctx.Err() != nil {
			enteredCanceled.Add(1)
		}
		active.Add(1)
		defer active.Add(-1)
		if started.Add(1) == workers {
			close(firstWave)
		}
		<-ctx.Done()
		return nil, ctx.Err()
	}}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	calls := make([]toolCall, total)
	for i := range calls {
		calls[i].Function.Name = "search"
		calls[i].Function.Arguments = fmt.Sprintf(`{"query":"item%d","kind":"entity"}`, i)
	}
	type outcome struct {
		results []string
		err     error
	}
	done := make(chan outcome, 1)
	go func() {
		results, err := s.runToolBatch(ctx, calls, &toolTranscript{}, nil)
		done <- outcome{results, err}
	}()
	select {
	case <-firstWave:
	case <-time.After(2 * time.Second):
		t.Fatal("first wave did not start")
	}
	cancel()
	select {
	case got := <-done:
		t.Logf("batch returned results=%d err=%v active=%d", len(got.results), got.err, active.Load())
	case <-time.After(2 * time.Second):
		t.Fatal("batch did not return after cancellation")
	}
	if got := started.Load(); got != workers {
		t.Fatalf("store starts=%d, starts with canceled context=%d, want %d starts and zero after cancel", got, enteredCanceled.Load(), workers)
	}
}

type reviewRawOutcomeStore struct {
	graphStore
	read func(context.Context) (graph.QueryResult, error)
}

func (s reviewRawOutcomeStore) RunReadQuery(ctx context.Context, _ string, _ map[string]any, _ int) (graph.QueryResult, error) {
	return s.read(ctx)
}

type reviewRawOutcome struct {
	once atomic.Bool
	live *atomic.Int32
}

func (v *reviewRawOutcome) MarshalJSON() ([]byte, error) {
	if v.once.CompareAndSwap(false, true) {
		v.live.Add(-1)
	}
	return []byte(`"result"`), nil
}

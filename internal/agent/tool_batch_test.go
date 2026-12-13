package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alessiosavi/go-knowledge-graph/internal/config"
	"github.com/alessiosavi/go-knowledge-graph/internal/graph"
	"github.com/alessiosavi/go-knowledge-graph/internal/obs"
)

type toolBatchSearchStore struct {
	productSearchToolStore
	search func(context.Context, string) ([]graph.EntitySearchRow, error)
}

func (s *toolBatchSearchStore) EntityTextSearchIn(ctx context.Context, query string, _ graph.Scope, _ int) ([]graph.EntitySearchRow, error) {
	return s.search(ctx, query)
}

func TestAskInstructionsParallelTranscriptBudget(t *testing.T) {
	for _, remaining := range []int{1024, 2, 1, 0} {
		t.Run(fmt.Sprintf("remaining=%d", remaining), func(t *testing.T) {
			cfg := enabledCfg("https://model.example")
			cfg.Agent.ContextBudgetKB = 1
			cfg.Agent.ParallelTools = 2
			second := askInstructionChunkCall
			second.id = "chunk-2"
			s, turns := askInstructionServer(t, cfg, strings.Repeat("x", 10000),
				toolCallsReply(askInstructionChunkCall, second), contentReply("Desk lamps."))
			ctx := t.Context()
			req := s.chatRequest(nil, []chatMessage{{Role: "user", Content: "Desk lamps?"}})
			req.Tools, req.ToolChoice = modelTools[false][false], "auto"
			reply, err := s.runTurn(ctx, req, false)
			if err != nil {
				t.Fatal(err)
			}
			// Seed bytes used by caller instructions and earlier tool results.
			used := s.contextBudgetBytes() - remaining
			transcript := toolTranscript{bytes: used, limitToolResults: true}
			if err := s.appendToolRound(ctx, &req, reply, &transcript, nil, false); err != nil {
				t.Fatal(err)
			}
			final := finalAnswerRequest(req, "")
			if _, err := s.budgetFinalAnswer(ctx, final, transcript.evidence, 1, false); err != nil {
				t.Fatal(err)
			}
			if len(*turns) != 2 || len((*turns)[1].Tools) != 0 {
				t.Fatalf("want two provider requests ending in a tools-less final")
			}
			var results []chatMessage
			for _, message := range (*turns)[1].Messages {
				if message.Role == "tool" {
					results = append(results, message)
				}
			}
			if len(results) != 2 || results[0].ToolCallID != askInstructionChunkCall.id || results[1].ToolCallID != second.id {
				t.Fatalf("want tool replies paired in order, got %+v", results)
			}
			sent := len(results[0].Content) + len(results[1].Content)
			// Every tool message carries content; past the budget each costs at most "{}".
			if results[0].Content == "" || results[1].Content == "" ||
				sent > max(remaining, 2*len(emptyToolResult)) || transcript.bytes != used+sent {
				t.Errorf("sent %d bytes with %d remaining, counted %d new bytes", sent, remaining, transcript.bytes-used)
			}
			if !s.contextBudgetReached(transcript) {
				t.Error("clipping should end tool retrieval even with unused bytes")
			}
			if remaining == 1024 && (!strings.Contains(results[0].Content, "Tool result truncated") || results[1].Content != "{}") {
				t.Error("want truncated evidence followed by a placeholder")
			}
			if remaining <= 2 && (results[0].Content != emptyToolResult || results[1].Content != emptyToolResult) {
				t.Error("want two-byte placeholders once the budget is spent")
			}
		})
	}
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
					s.store = &toolBatchSearchStore{search: func(ctx context.Context, query string) ([]graph.EntitySearchRow, error) {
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
	metrics := obs.New()
	s.SetMetrics(metrics)
	firstWave := make(chan struct{})
	var started, active, enteredCanceled atomic.Int32
	s.store = &toolBatchSearchStore{search: func(ctx context.Context, _ string) ([]graph.EntitySearchRow, error) {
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
	ctx = s.evidenceContext(ctx, "items", nil)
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
	families, err := metrics.Registry().Gather()
	if err != nil {
		t.Fatal(err)
	}
	// Count executions even when cancellation stops a call before its store read.
	var executions uint64
	for _, family := range families {
		if family.GetName() != "gkg_request_duration_seconds" {
			continue
		}
		for _, metric := range family.GetMetric() {
			for _, label := range metric.GetLabel() {
				if label.GetName() == "surface" && label.GetValue() == "agent_tool" {
					executions += metric.GetHistogram().GetSampleCount()
				}
			}
		}
	}
	if executions != workers {
		t.Errorf("agent_tool executions = %d, want %d", executions, workers)
	}
}

package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/alessiosavi/go-knowledge-graph/internal/config"
	"github.com/alessiosavi/go-knowledge-graph/internal/graph"
	"github.com/alessiosavi/go-knowledge-graph/internal/obs"
)

const askIDHeaderTest = "X-Gkg-Ask-Id"

func captureAskLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(obs.LogTo(&logs))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return &logs
}

func logRecords(t *testing.T, data string, msg string) []map[string]any {
	t.Helper()
	var records []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(data), "\n") {
		if line == "" {
			continue
		}
		var record map[string]any
		if err := json.Unmarshal([]byte(line), &record); err != nil {
			t.Fatal(err)
		}
		if record["msg"] == msg {
			records = append(records, record)
		}
	}
	return records
}

func wantLogFields(t *testing.T, record, want map[string]any) {
	t.Helper()
	for field, value := range want {
		if record[field] != value {
			t.Errorf("%s = %v, want %v", field, record[field], value)
		}
	}
	if record["level"] != "INFO" {
		t.Errorf("log level = %v", record["level"])
	}
	if ms, ok := record["duration_ms"].(float64); !ok || ms < 0 {
		t.Errorf("duration_ms = %v", record["duration_ms"])
	}
}

func wantAskID(t *testing.T, rr *httptest.ResponseRecorder, logs string) string {
	t.Helper()
	id := rr.Result().Header.Get(askIDHeaderTest)
	if !regexp.MustCompile(`^ask_[0-9a-f]{24}$`).MatchString(id) {
		t.Errorf("response ask ID = %q", id)
	}
	httpLogs := logRecords(t, logs, "http")
	if len(httpLogs) != 1 || httpLogs[0]["ask_id"] != id {
		t.Errorf("access log does not include %q: %v", id, httpLogs)
	}
	return id
}

func TestAgentAskLogHTTPJourneys(t *testing.T) {
	for _, route := range []string{"ask", "ask_stream", "answer"} {
		t.Run(route, func(t *testing.T) {
			logs := captureAskLogs(t)
			var access bytes.Buffer
			question := "  Find my shopper's lamp.  "
			final := "  Here is the full **answer**.  "
			replies := []stubResponse{contentReply(final)}
			if route == "answer" {
				final = "  Here's the lamp [[product:shop.example:a]].  "
				replies = []stubResponse{toolCallReply("c1", "traverse", `{"id":"a"}`), contentReply(final)}
			}
			store := &answerHTTPStore{answerTestStore: &answerTestStore{}}
			s, stub := newAnswerHTTPServer(t, store, 2, replies...)
			path, h := "/v1/agent/ask", s.AskHandler()
			if route == "ask_stream" {
				s.cfg.Agent.Stream = true
				stub.withStream(sseContent(final), sseDone)
				path, h = "/v1/agent/ask/stream", s.StreamHandler()
			} else if route == "answer" {
				path, h = "/v1/agent/answer", s.AnswerHandler()
			}
			body, _ := json.Marshal(AskRequest{Question: question, Domain: answerTestDomain})
			rr := doReq(t, obs.RequestLogger(obs.LogTo(&access))(h), "POST", path, string(body), nil)
			if rr.Code != 200 {
				t.Fatalf("status = %d, body = %s", rr.Code, rr.Body)
			}
			id := wantAskID(t, rr, access.String())
			records := logRecords(t, logs.String(), "agent ask")
			if len(records) != 1 {
				t.Fatalf("ask lines = %d, want 1", len(records))
			}
			wantLogFields(t, records[0], map[string]any{
				"ask_id": id, "route": route, "model": "stub-model", "domain": answerTestDomain,
				"question": question, "answer": final, "outcome": "answered",
				"step_budget_reached": false, "context_budget_reached": false,
			})
			if route == "answer" {
				calls := logRecords(t, logs.String(), "agent tool call")
				if len(calls) != 1 {
					t.Fatalf("answer tool lines = %d", len(calls))
				}
				wantLogFields(t, calls[0], map[string]any{
					"ask_id": id, "route": route, "step": float64(1), "call": float64(1),
					"tool": "traverse", "arguments": `{"id":"a"}`, "refused": "tool_not_allowed", "outcome": "error",
				})
			}
		})
	}
}

type askLogStore struct{ scopeProductStore }

func (askLogStore) ResolveScope(_ context.Context, slug string) (graph.Scope, error) {
	return graph.Exact(slug), nil
}

func TestAgentAskLogCallsAndModes(t *testing.T) {
	for _, mode := range []string{"calls", "full", "off"} {
		t.Run(mode, func(t *testing.T) {
			t.Setenv("GKG_AGENT_LOG", mode)
			logs := captureAskLogs(t)
			var access bytes.Buffer
			const args = `{ "query" : "shopper sekret-key", "unknown": [1,2] }`
			calls := make([]scriptedCall, 9)
			for i := range calls {
				calls[i] = scriptedCall{fmt.Sprintf("c%d", i+1), "list_features", args}
			}
			stub := newLLMStub(t, toolCallsReply(calls...), contentReply("Full answer with sekret-key."))
			cfg, err := config.Load("")
			if err != nil {
				t.Fatal(err)
			}
			cfg.Agent.Enabled, cfg.Agent.Stream = true, false
			cfg.Agent.BaseURL, cfg.Agent.Model, cfg.Agent.APIKey = stub.srv.URL, "stub-model", "sekret-key"
			cfg.Agent.MaxSteps = 1
			s := NewServer(cfg, nil, nil)
			s.store = &askLogStore{}
			rr := postAsk(t, obs.RequestLogger(obs.LogTo(&access))(s.AskHandler()), `{"question":"Shopper mentioned sekret-key."}`)
			if rr.Code != http.StatusOK {
				t.Fatalf("status = %d, body = %s", rr.Code, rr.Body)
			}
			id := wantAskID(t, rr, access.String())
			toolLogs, asks := logRecords(t, logs.String(), "agent tool call"), logRecords(t, logs.String(), "agent ask")
			if mode == "off" {
				if len(toolLogs)+len(asks) != 0 {
					t.Fatalf("off emitted %d agent records", len(toolLogs)+len(asks))
				}
				return
			}
			if strings.Contains(logs.String(), "sekret-key") {
				t.Fatal("configured credential leaked into logs")
			}
			if len(toolLogs) != len(calls) || len(asks) != 1 {
				t.Fatalf("tool lines = %d, ask lines = %d", len(toolLogs), len(asks))
			}
			var wire AskResponse
			if err := json.Unmarshal(rr.Body.Bytes(), &wire); err != nil {
				t.Fatal(err)
			}
			for i, record := range toolLogs {
				outcome, refused := "ok", ""
				if i == 8 {
					outcome, refused = "error", "step_cap"
					if record["error"] != "tool-call budget for this step exceeded" {
						t.Errorf("step cap error = %v", record["error"])
					}
				}
				wantLogFields(t, record, map[string]any{
					"ask_id": id, "route": "ask", "step": float64(1), "call": float64(i + 1),
					"tool": "list_features", "arguments": strings.ReplaceAll(args, "sekret-key", "[redacted]"),
					"outcome": outcome, "refused": refused,
					"result_bytes": float64(len(wire.Evidence[i].Result)), "transcript_truncated": false,
				})
				result, hasResult := record["result"]
				if (mode == "full") != hasResult || hasResult && result != string(wire.Evidence[i].Result) {
					t.Errorf("mode %s returned result %v", mode, result)
				}
			}
			wantLogFields(t, asks[0], map[string]any{
				"ask_id": id, "route": "ask", "question": "Shopper mentioned [redacted].", "answer": "Full answer with [redacted].",
				"steps": float64(1), "tool_calls": float64(9), "refused_step_cap": float64(1),
				"refused_context_budget": float64(0), "refused_tool_not_allowed": float64(0),
				"step_budget_reached": true, "context_budget_reached": false, "outcome": "answered",
			})
			for _, msg := range []string{"agent tool call", "agent ask"} {
				for _, line := range strings.Split(logs.String(), "\n") {
					if strings.Contains(line, `"msg":"`+msg+`"`) {
						t.Log(line)
						break
					}
				}
			}
			t.Log(strings.TrimSpace(access.String()))
		})
	}
}

func TestAgentAskLogPlanAndTimeout(t *testing.T) {
	t.Run("plan", func(t *testing.T) {
		t.Setenv("GKG_AGENT_LOG", "full")
		logs := captureAskLogs(t)
		stub := newLLMStub(t, stubResponse{status: 400}, contentReply(`{"tool_calls":[{"name":"list_features","arguments":{ "query": "lamp" }}]}`), contentReply("Plan answer."))
		cfg, err := config.Load("")
		if err != nil {
			t.Fatal(err)
		}
		cfg.Agent.Enabled, cfg.Agent.Stream, cfg.Agent.BaseURL = true, false, stub.srv.URL
		s := NewServer(cfg, nil, nil)
		s.store = &askLogStore{}
		rr := postAsk(t, s.AskHandler(), `{"question":"Lamps?"}`)
		records := logRecords(t, logs.String(), "agent tool call")
		if rr.Code != 200 || len(records) != 1 {
			t.Fatalf("status = %d, plan tool lines = %d", rr.Code, len(records))
		}
		wantLogFields(t, records[0], map[string]any{
			"ask_id": rr.Header().Get(askIDHeaderTest), "step": float64(1), "call": float64(1),
			"tool": "list_features", "arguments": `{ "query": "lamp" }`, "refused": "",
		})
		msgs := requestMessages(t, stub.requests[2])
		if !strings.Contains(msgs[len(msgs)-1]["content"].(string), records[0]["result"].(string)) {
			t.Error("plan log did not copy the model-facing result")
		}
	})

	for _, tc := range []struct {
		name, outcome string
		err           error
	}{
		{"error", "error", errors.New("connection failed")},
		{"timeout", "timeout", context.DeadlineExceeded},
		{"canceled", "canceled", context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureAskLogs(t)
			s := NewServer(enabledCfg("http://fixture.invalid"), nil, nil)
			s.llm.backoff = nil
			s.llm.http.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) {
				return nil, tc.err
			})
			for _, h := range []http.Handler{s.AskHandler(), s.StreamHandler()} {
				rr := postAsk(t, h, `{"question":"question before provider failure"}`)
				records := logRecords(t, logs.String(), "agent ask")
				if len(records) != 1 {
					t.Fatalf("ask lines = %d, want 1", len(records))
				}
				wantLogFields(t, records[0], map[string]any{
					"ask_id": rr.Header().Get(askIDHeaderTest), "outcome": tc.outcome,
					"question": "question before provider failure", "answer": "",
				})
				logs.Reset()
			}
		})
	}
}

func TestAgentAskLogAnswerHydrationTimeout(t *testing.T) {
	logs := captureAskLogs(t)
	store := &answerHTTPStore{
		answerTestStore: &answerTestStore{},
		readCards: func(ctx context.Context) error {
			<-ctx.Done()
			return errors.New("graph returned an error after its deadline")
		},
		cards: graph.ProductCards{},
	}
	s, _ := newAnswerHTTPServer(t, store, 1, contentReply("The raw reply."))
	s.timeout = 100 * time.Millisecond
	rr := postAnswer(t, s, validAnswerQuestion)
	records := logRecords(t, logs.String(), "agent ask")
	if rr.Code != http.StatusGatewayTimeout || len(records) != 1 {
		t.Fatalf("status = %d, ask lines = %d", rr.Code, len(records))
	}
	wantLogFields(t, records[0], map[string]any{
		"ask_id": rr.Header().Get(askIDHeaderTest), "outcome": "timeout", "answer": "The raw reply.",
	})
}

func TestAgentAskLogContextBudget(t *testing.T) {
	logs := captureAskLogs(t)
	longTool := "unknown-" + strings.Repeat("x", toolResultCap)
	longArgs := `{"shopper":"` + strings.Repeat("lamp ", 150) + `"}`
	stub := newLLMStub(t,
		toolCallsReply(scriptedCall{"c1", longTool, longArgs}, scriptedCall{"c2", "list_features", "{}"}),
		contentReply("The budget answer."),
	)
	cfg := enabledCfg(stub.srv.URL)
	cfg.Agent.Log, cfg.Agent.ContextBudgetKB = config.AgentLogFull, 1
	s := NewServer(cfg, nil, nil)
	s.store = &askLogStore{}
	rr := postAsk(t, s.AskHandler(), `{"question":"Find lamps."}`)
	calls := logRecords(t, logs.String(), "agent tool call")
	asks := logRecords(t, logs.String(), "agent ask")
	if rr.Code != 200 || len(calls) != 2 || len(asks) != 1 {
		t.Fatalf("status = %d, tool lines = %d, ask lines = %d", rr.Code, len(calls), len(asks))
	}
	var response AskResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	msgs := requestMessages(t, stub.requests[1])
	for i, call := range calls {
		if got, want := call["result"], msgs[3+i]["content"]; got != want {
			t.Errorf("call %d logged result differs from the model transcript", i+1)
		}
		wantLogFields(t, call, map[string]any{
			"result_bytes": float64(len(response.Evidence[i].Result)), "outcome": "error",
			"transcript_truncated": i == 0,
		})
	}
	if calls[0]["arguments"] != longArgs || calls[1]["refused"] != "context_budget" {
		t.Error("full arguments or context budget refusal missing")
	}
	wantLogFields(t, asks[0], map[string]any{
		"step_budget_reached": false, "context_budget_reached": true,
		"refused_context_budget": float64(1), "tool_calls": float64(2),
	})
}

func TestAgentAskLogFinalOutcomes(t *testing.T) {
	for _, tc := range []struct {
		outcome, raw string
		reply        stubResponse
		toolTurn     bool
	}{
		{"no_answer", "  ", contentReply("  "), false},
		{"truncated", "Partial answer", stubResponse{status: 200, body: `{"choices":[{"message":{"content":"Partial answer"},"finish_reason":"length"}]}`}, false},
		{"final_turn_failed", "", stubResponse{status: 503}, true},
	} {
		t.Run(tc.outcome, func(t *testing.T) {
			logs := captureAskLogs(t)
			replies := []stubResponse{tc.reply}
			if tc.toolTurn {
				replies = append([]stubResponse{toolCallReply("c1", "list_features", "{}")}, replies...)
			}
			stub := newLLMStub(t, replies...)
			cfg := enabledCfg(stub.srv.URL)
			cfg.Agent.MaxSteps = 1
			s := NewServer(cfg, nil, nil)
			s.llm.backoff = nil
			rr := postAsk(t, s.AskHandler(), `{"question":"Find lamps."}`)
			records := logRecords(t, logs.String(), "agent ask")
			if rr.Code != 200 || len(records) != 1 {
				t.Fatalf("status = %d, ask lines = %d", rr.Code, len(records))
			}
			wantLogFields(t, records[0], map[string]any{"outcome": tc.outcome, "answer": tc.raw})
		})
	}
}

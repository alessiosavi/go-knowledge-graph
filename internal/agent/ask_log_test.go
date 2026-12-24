package agent

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/alessiosavi/go-knowledge-graph/internal/api"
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
	forAskViews(t, testAgentAskLogHTTPJourneys)
}

func testAgentAskLogHTTPJourneys(t *testing.T, view bool) {
	for _, route := range []string{"ask", "sse", "responses"} {
		t.Run(route, func(t *testing.T) {
			logs := captureAskLogs(t)
			var access bytes.Buffer
			question := "  Find my shopper's lamp.  "
			final := "  Here is the full **answer**.  "
			replies := []stubResponse{contentReply(final)}
			if route == "responses" {
				final = "  Here's the lamp [[product:shop.example:a]].  "
				replies = []stubResponse{toolCallReply("c1", "traverse", `{"id":"a"}`), contentReply(final)}
			}
			store := &answerHTTPStore{answerTestStore: &answerTestStore{}}
			s, stub := newAnswerHTTPServer(t, store, 2, replies...)
			s.cfg.Agent.AskView = view
			path, h := "/v1/agent/ask", s.AskHandler()
			headers := map[string]string{}
			body, _ := json.Marshal(AskRequest{Question: question, Domain: answerTestDomain})
			logRoute := route
			if route == "sse" {
				s.cfg.Agent.Stream = true
				stub.withStream(sseContent(final), sseDone)
				headers["Accept"], logRoute = askSSE, "ask"
			} else if route == "responses" {
				path, h = responseTestPath, s.ResponsesHandler()
				body, _ = json.Marshal(map[string]string{"input": question, "domain": answerTestDomain})
			}
			rr := doReq(t, obs.RequestLogger(obs.LogTo(&access))(h), "POST", path, string(body), headers)
			if rr.Code != 200 {
				t.Fatalf("status = %d, body = %s", rr.Code, rr.Body)
			}
			id := wantAskID(t, rr, access.String())
			records := logRecords(t, logs.String(), "agent ask")
			if len(records) != 1 {
				t.Fatalf("ask lines = %d, want 1", len(records))
			}
			wantLogFields(t, records[0], map[string]any{
				"ask_id": id, "route": logRoute, "model": "stub-model", "domain": answerTestDomain,
				"question": question, "answer": final, "outcome": "answered",
				"step_budget_reached": false, "context_budget_reached": false,
			})
			if route == "responses" {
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

func TestResponsesAskIDCorrelation(t *testing.T) {
	logs := captureAskLogs(t)
	s, _ := newAnswerHTTPServer(t, answerJourneyStore(), 2,
		toolCallsReply(scriptedCall{"search-1", "search", lampSearch}, scriptedCall{"search-2", "search", lampSearch}),
		contentReply("Here is the answer."),
	)
	s.cfg.Server.APIKey = "fixture-bearer"
	s.cfg.Server.EdgeAssertionKey = "fixture-edge-assertion"
	rest := api.NewServer(s.cfg, nil, nil)
	rest.Mount("POST "+api.ResponsesPath, s.ResponsesHandler())
	access, err := os.CreateTemp(t.TempDir(), "access-log")
	if err != nil {
		t.Fatal(err)
	}
	defer access.Close()
	previous := os.Stderr
	os.Stderr = access // Handler captures the access logger at construction.
	h := rest.Handler()
	os.Stderr = previous
	readAccess := func(t *testing.T) string {
		t.Helper()
		data, err := os.ReadFile(access.Name())
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}

	t.Run("completed", func(t *testing.T) {
		rr := doReq(t, h, http.MethodPost, api.ResponsesPath, responseBody(`,"max_tool_calls":1,"include":["tool_calls"]`), map[string]string{
			"Authorization":        "Bearer " + s.cfg.Server.APIKey,
			"X-Gkg-Edge-Assertion": s.cfg.Server.EdgeAssertionKey,
			"X-Gkg-Caller":         "alice",
		})
		response := checkResponse(t, rr)
		id := wantAskID(t, rr, readAccess(t))
		var bodyID string
		if err := json.Unmarshal(response["id"], &bodyID); err != nil || bodyID != id {
			t.Errorf("response body ID = %q, header ID = %q, error = %v", bodyID, id, err)
		}
		asks := logRecords(t, logs.String(), "agent ask")
		calls := logRecords(t, logs.String(), "agent tool call")
		if len(asks) != 1 || len(calls) != 2 {
			t.Fatalf("ask lines = %d, tool lines = %d", len(asks), len(calls))
		}
		wantLogFields(t, asks[0], map[string]any{
			"ask_id": id, "route": "responses", "domain": "catalog", "question": "Find lamps",
			"outcome": "answered", "tool_calls": float64(2), "refused_response_cap": float64(1),
		})
		wantLogFields(t, calls[0], map[string]any{"ask_id": id, "route": "responses", "refused": ""})
		wantLogFields(t, calls[1], map[string]any{"ask_id": id, "route": "responses", "refused": "response_cap"})
		var executed []EvidenceItem
		if err := json.Unmarshal(response["tool_calls"], &executed); err != nil || len(executed) != 1 {
			t.Errorf("executed calls = %s (%v)", response["tool_calls"], err)
		}
	})

	t.Run("unauthorized", func(t *testing.T) {
		if err := access.Truncate(0); err != nil {
			t.Fatal(err)
		}
		if _, err := access.Seek(0, 0); err != nil {
			t.Fatal(err)
		}
		rr := doReq(t, h, http.MethodPost, api.ResponsesPath, validResponseInput, nil)
		expectAnswerHTTP(t, rr, http.StatusUnauthorized, "unauthorized", "")
		wantAskID(t, rr, readAccess(t))
	})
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
			cfg.Agent.MaxCallsPerStep = 8 // nine calls: the ninth is refused by the per-turn cap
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
			for _, h := range []http.Handler{s.AskHandler(), s.streamHandler()} {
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
	for _, route := range []struct {
		name string
		post func(*testing.T, *Server) *httptest.ResponseRecorder
	}{
		{"responses", func(_ *testing.T, s *Server) *httptest.ResponseRecorder {
			return postResponse(s, validResponseInput)
		}},
	} {
		t.Run(route.name, func(t *testing.T) {
			logs := captureAskLogs(t)
			store := &answerHTTPStore{
				answerTestStore: &answerTestStore{},
				readCards: func(ctx context.Context) error {
					<-ctx.Done()
					return errors.New("graph returned an error after its deadline")
				},
			}
			s, _ := newAnswerHTTPServer(t, store, 1, contentReply("The raw reply."))
			s.timeout = 100 * time.Millisecond
			rr := route.post(t, s)
			expectAnswerHTTP(t, rr, http.StatusGatewayTimeout, "agent_timeout", "")
			records := logRecords(t, logs.String(), "agent ask")
			id := rr.Header().Get(askIDHeaderTest)
			if id == "" || len(records) != 1 {
				t.Fatalf("ask ID = %q, ask lines = %d", id, len(records))
			}
			wantLogFields(t, records[0], map[string]any{
				"ask_id": id, "route": route.name, "outcome": "timeout", "answer": "The raw reply.",
			})
		})
	}
}

func TestResponsesProviderCancellation(t *testing.T) {
	logs := captureAskLogs(t)
	s, _ := newAnswerHTTPServer(t, answerJourneyStore(), 1)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var called bool
	s.llm.http.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		called = true
		cancel()
		if !errors.Is(r.Context().Err(), context.Canceled) {
			t.Errorf("model request context did not inherit cancellation: %v", r.Context().Err())
		}
		return nil, context.Canceled
	})
	r := httptest.NewRequestWithContext(ctx, http.MethodPost, api.ResponsesPath, strings.NewReader(validResponseInput))
	rr := httptest.NewRecorder()
	s.ResponsesHandler().ServeHTTP(rr, r)
	expectAnswerHTTP(t, rr, http.StatusGatewayTimeout, "agent_timeout", "")
	records := logRecords(t, logs.String(), "agent ask")
	id := rr.Header().Get(askIDHeaderTest)
	if !called || id == "" || len(records) != 1 {
		t.Fatalf("model called = %t, ask ID = %q, ask lines = %d", called, id, len(records))
	}
	wantLogFields(t, records[0], map[string]any{
		"ask_id": id, "route": "responses", "outcome": "canceled",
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
	cfg.Agent.Log, cfg.Agent.ContextBudgetKB, cfg.Agent.ParallelTools = config.AgentLogFull, 1, 1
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

type askLogDocumentStore struct {
	askLogStore
	doc graph.Document
}

func (s askLogDocumentStore) DocumentsInWindow(context.Context, graph.Status, graph.Scope, int, graph.DateWindow) ([]graph.Document, error) {
	return []graph.Document{s.doc}, nil
}

func TestAgentAskLogCredentialAcrossResultCap(t *testing.T) {
	const credential = "fixture-credential-at-cap-boundary"
	const note = "\n[Tool result truncated; narrow the query to retrieve a smaller result.]"
	const visiblePrefix = 11
	store := askLogDocumentStore{doc: graph.Document{Source: credential + strings.Repeat("é", 64)}}
	resultJSON := func() string {
		t.Helper()
		raw, err := json.Marshal(documentsOut{Documents: toDocumentOuts([]graph.Document{store.doc})})
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	cut := toolResultCap - len(note)
	store.doc.Source = strings.Repeat("x", cut-strings.Index(resultJSON(), credential)-visiblePrefix) + store.doc.Source
	raw := resultJSON()
	if !strings.HasSuffix(raw[:cut], credential[:visiblePrefix]) {
		t.Fatal("fixture credential does not straddle the transcript boundary")
	}
	wantTranscript := raw[:cut] + note
	wantLog := raw[:cut-visiblePrefix] + "[redacted]" + note // the next rune would cross the byte cap

	for _, path := range []struct {
		name    string
		replies []stubResponse
	}{
		{"native", []stubResponse{toolCallReply("c1", "list_documents", `{}`), contentReply("Finished.")}},
		{"plan", []stubResponse{{status: http.StatusBadRequest}, contentReply(`{"tool_calls":[{"name":"list_documents","arguments":{}}]}`), contentReply("Finished.")}},
	} {
		t.Run(path.name, func(t *testing.T) {
			logs := captureAskLogs(t)
			stub := newLLMStub(t, path.replies...)
			cfg := enabledCfg(stub.srv.URL)
			cfg.Agent.Log, cfg.Agent.APIKey = config.AgentLogFull, credential
			s := NewServer(cfg, nil, nil)
			s.store = &store
			rr := postAsk(t, s.AskHandler(), `{"question":"Which documents are available?"}`)
			calls := logRecords(t, logs.String(), "agent tool call")
			if rr.Code != http.StatusOK || len(calls) != 1 || len(stub.requests) != len(path.replies) {
				t.Fatalf("status = %d, tool records = %d, model requests = %d", rr.Code, len(calls), len(stub.requests))
			}
			if strings.Contains(logs.String(), credential[:8]) {
				t.Error("at least eight bytes of the credential prefix leaked into logs")
			}
			if calls[0]["result"] != wantLog {
				t.Error("logged result did not mask the credential and cap at the next rune boundary")
			}
			wantLogFields(t, calls[0], map[string]any{"result_bytes": float64(len(raw)), "transcript_truncated": true})
			msgs := requestMessages(t, stub.requests[len(stub.requests)-1])
			if path.name == "plan" {
				wantTranscript := "Tool results:\n" + `{"arguments":{},"tool":"list_documents"}` + "\n" + wantTranscript + "\n\n" + planFinalPrompt
				if msgs[len(msgs)-1]["content"] != wantTranscript {
					t.Error("plan transcript bytes differ")
				}
			} else if msgs[len(msgs)-1]["content"] != wantTranscript {
				t.Error("native transcript bytes differ")
			}
		})
	}
}

func TestAgentAskLogConfiguredCredentials(t *testing.T) {
	logs := captureAskLogs(t)
	cfg := enabledCfg("")
	const user, password = "proxy-fixture<User>", "proxy-fixture\"Password\\"
	proxy := url.URL{Scheme: "http", Host: "proxy.example", User: url.UserPassword(user, password)}
	cfg.Ingest.FetchProxy = proxy.String()
	cfg.Server.APIKey = "fixture-server-key"
	cfg.Server.EdgeAssertionKey = "fixture-edge-assertion-key"
	cfg.Agent.APIKey = "fixture-agent-key"
	cfg.Memgraph.User = "fixture-graph-user"
	cfg.Memgraph.Password = "fixture-graph-password"
	cfg.Extractor.OpenAI.APIKey = "fixture-extractor-key"
	cfg.Embedder.APIKey = "fixture-embedder-key"
	cfg.Converter.APIKey = "fixture-converter-key"
	cfg.Judge.APIKey = "fixture-judge-key"
	cfg.Judge.BaseURL = "https://example.com/v1?api_key=fixture-judge-url-key&region=fixture-region"
	basic := base64.StdEncoding.EncodeToString([]byte(user + ":" + password))
	secrets := []string{password, user + ":" + password, basic, cfg.Server.APIKey, cfg.Server.EdgeAssertionKey, cfg.Agent.APIKey, cfg.Memgraph.Password,
		cfg.Extractor.OpenAI.APIKey, cfg.Embedder.APIKey, cfg.Converter.APIKey, cfg.Judge.APIKey, "fixture-judge-url-key"}
	type fixtureArguments struct {
		Values []string `json:"values"`
		Region string   `json:"region"`
	}
	args, err := json.Marshal(fixtureArguments{Values: secrets, Region: "fixture-region"})
	if err != nil {
		t.Fatal(err)
	}
	stub := newLLMStub(t, toolCallReply("first", "list_features", string(args)), contentReply(proxy.String()))
	cfg.Agent.BaseURL = stub.srv.URL
	s := NewServer(cfg, nil, nil)
	s.store = &askLogStore{}
	question := "Find a lamp. " + strings.Join(secrets, " ")
	body, _ := json.Marshal(AskRequest{Question: question})
	rr := postAsk(t, s.AskHandler(), string(body))
	asks := logRecords(t, logs.String(), "agent ask")
	calls := logRecords(t, logs.String(), "agent tool call")
	if rr.Code != 200 || len(asks) != 1 || len(calls) != 1 {
		t.Fatalf("status = %d, ask lines = %d, tool lines = %d", rr.Code, len(asks), len(calls))
	}
	var loggedArgs fixtureArguments
	if err := json.Unmarshal([]byte(calls[0]["arguments"].(string)), &loggedArgs); err != nil {
		t.Fatal("redacted arguments are invalid JSON")
	}
	if len(loggedArgs.Values) != len(secrets) {
		t.Fatal("redaction changed the structure of the tool arguments")
	}
	for i, secret := range secrets {
		if strings.Contains(asks[0]["question"].(string), secret) || strings.Contains(loggedArgs.Values[i], secret) {
			t.Errorf("configured credential %d leaked", i)
		}
	}
	if loggedArgs.Region != "fixture-region" {
		t.Error("redaction changed an ordinary URL parameter")
	}
	if answer := asks[0]["answer"].(string); strings.Contains(answer, proxy.User.String()) || !strings.Contains(answer, "@proxy.example") {
		t.Error("redaction did not preserve the proxy host while masking URL userinfo")
	}
}

// A username next to a password is an identity, not a secret: the default
// Memgraph user "gkg" must not mask the product name in logged text.
func TestAgentAskLogKeepsUsernamesWithPasswords(t *testing.T) {
	logs := captureAskLogs(t)
	stub := newLLMStub(t, contentReply("gkg stores documents."))
	cfg := enabledCfg(stub.srv.URL)
	cfg.Memgraph.User, cfg.Memgraph.Password = "gkg", "fixture-graph-password"
	cfg.Ingest.FetchProxy = "http://proxyuser:fixture-proxy-password@proxy.example"
	s := NewServer(cfg, nil, nil)
	rr := postAsk(t, s.AskHandler(), `{"question":"What does gkg store for proxyuser? fixture-graph-password fixture-proxy-password"}`)
	records := logRecords(t, logs.String(), "agent ask")
	if rr.Code != 200 || len(records) != 1 {
		t.Fatalf("status = %d, ask lines = %d", rr.Code, len(records))
	}
	if question := records[0]["question"].(string); question != "What does gkg store for proxyuser? [redacted] [redacted]" {
		t.Errorf("question = %q", question)
	}
	if records[0]["answer"] != "gkg stores documents." {
		t.Errorf("answer = %q", records[0]["answer"])
	}
}

// A URL username without a password is the credential (token-as-username).
func TestAgentAskLogRedactsPasswordlessURLUser(t *testing.T) {
	logs := captureAskLogs(t)
	stub := newLLMStub(t, contentReply("done"))
	cfg := enabledCfg(stub.srv.URL)
	cfg.Ingest.FetchProxy = "http://fixture-token-user@proxy.example"
	s := NewServer(cfg, nil, nil)
	rr := postAsk(t, s.AskHandler(), `{"question":"Use fixture-token-user now"}`)
	records := logRecords(t, logs.String(), "agent ask")
	if rr.Code != 200 || len(records) != 1 || records[0]["question"] != "Use [redacted] now" {
		t.Fatalf("status = %d, records = %v", rr.Code, records)
	}
}

func TestAgentAskLogPreservesLiteralRedacted(t *testing.T) {
	logs := captureAskLogs(t)
	stub := newLLMStub(t, contentReply("The label says REDACTED."))
	s := NewServer(enabledCfg(stub.srv.URL), nil, nil)
	rr := postAsk(t, s.AskHandler(), `{"question":"Does the label say REDACTED? My example is sekret-key."}`)
	records := logRecords(t, logs.String(), "agent ask")
	if rr.Code != 200 || len(records) != 1 {
		t.Fatalf("status = %d, ask lines = %d", rr.Code, len(records))
	}
	if question := records[0]["question"].(string); !strings.HasPrefix(question, "Does the label say REDACTED? My example is ") || strings.Contains(question, "sekret-key") {
		t.Errorf("question did not preserve shopper text and redact the credential: %q", question)
	}
	if records[0]["answer"] != "The label says REDACTED." {
		t.Errorf("answer = %q", records[0]["answer"])
	}
}

func TestAgentAskLogRefusesUnexpectedFinalTools(t *testing.T) {
	forAskViews(t, testAgentAskLogRefusesUnexpectedFinalTools)
}

func testAgentAskLogRefusesUnexpectedFinalTools(t *testing.T, view bool) {
	final := toolCallsReply(
		scriptedCall{"final1", "list_features", `{"query":"one"}`},
		scriptedCall{"final2", "search", `{"query":"two"}`},
	)
	for _, path := range []string{"budget", "plan"} {
		t.Run(path, func(t *testing.T) {
			logs := captureAskLogs(t)
			replies := []stubResponse{toolCallReply("first", "list_features", "{}"), final}
			if path == "plan" {
				replies = []stubResponse{
					{status: http.StatusBadRequest},
					contentReply(`{"tool_calls":[{"name":"list_features","arguments":{}}]}`),
					final,
				}
			}
			stub := newLLMStub(t, replies...)
			cfg := enabledCfg(stub.srv.URL)
			if path == "budget" {
				cfg.Agent.MaxSteps = 1
			}
			s := NewServer(cfg, nil, nil)
			s.cfg.Agent.AskView = view
			s.store = &askLogStore{}
			rr := postAsk(t, s.AskHandler(), `{"question":"Find lamps."}`)
			if view && path == "plan" {
				if rr.Code != 502 || !strings.Contains(rr.Body.String(), errAskViewToolsUnsupported.Error()) {
					t.Fatalf("tool rejection HTTP %d: %s", rr.Code, rr.Body)
				}
				return
			}
			var response AskResponse
			if err := json.Unmarshal(rr.Body.Bytes(), &response); err != nil {
				t.Fatal(err)
			}
			if rr.Code != 200 || response.Answer != NoAnswerText || len(response.Evidence) != 1 || response.Steps != 1 {
				t.Fatalf("status = %d, unexpected response: %+v", rr.Code, response)
			}
			if request := stub.requests[len(stub.requests)-1]; request["tools"] != nil {
				t.Fatal("final request included tools")
			}
			calls := logRecords(t, logs.String(), "agent tool call")
			asks := logRecords(t, logs.String(), "agent ask")
			if len(calls) != 3 || len(asks) != 1 {
				t.Fatalf("tool lines = %d, ask lines = %d", len(calls), len(asks))
			}
			for i, tool := range []string{"list_features", "search"} {
				wantLogFields(t, calls[i+1], map[string]any{
					"step": float64(2), "call": float64(i + 1), "tool": tool,
					"arguments": `{"query":"` + []string{"one", "two"}[i] + `"}`,
					"refused":   obs.RefusedToolNotAllowed, "result_bytes": float64(0),
					"transcript_truncated": false,
				})
			}
			wantLogFields(t, asks[0], map[string]any{
				"steps": float64(2), "tool_calls": float64(3), "refused_tool_not_allowed": float64(2),
				"step_budget_reached": path == "budget",
			})
		})
	}
}

func TestAgentAskLogStreamLengthOutcome(t *testing.T) {
	forAskViews(t, testAgentAskLogStreamLengthOutcome)
}

func testAgentAskLogStreamLengthOutcome(t *testing.T, view bool) {
	logs := captureAskLogs(t)
	const partial = "The partial answer."
	stub := newLLMStub(t).withStream(sseContent(partial), sseFinish("length"),
		"data: {\"choices\":[{\"delta\":{},\"finish_reason\":null}]}\n\n", sseDone)
	cfg := enabledCfg(stub.srv.URL)
	cfg.Agent.Stream = true
	s := NewServer(cfg, nil, nil)
	s.cfg.Agent.AskView = view
	rr := postStream(t, s.AskHandler(), "Find lamps.")
	events := parseSSE(t, rr.Body.String())
	if rr.Code != 200 || len(events) != 4 || events[0] != (sseEvent{name: "comment", data: "connected"}) ||
		events[1].name != "status" || events[2].name != "delta" || events[3].name != "done" {
		t.Fatalf("status = %d, unexpected SSE events: %+v", rr.Code, events)
	}
	var delta struct{ Text string }
	if err := json.Unmarshal([]byte(events[2].data), &delta); err != nil || delta.Text != partial {
		t.Errorf("delta = %+v, err = %v, want %q", delta, err, partial)
	}
	terminal := events[3]
	var done AskResponse
	if err := json.Unmarshal([]byte(terminal.data), &done); err != nil || done.Answer != partial {
		t.Fatalf("unexpected done event: %s", terminal.data)
	}
	records := logRecords(t, logs.String(), "agent ask")
	if len(records) != 1 {
		t.Fatalf("ask lines = %d", len(records))
	}
	wantLogFields(t, records[0], map[string]any{"outcome": "truncated", "answer": partial})
}

type oversizeAnswerLogStore struct{ *answerHTTPStore }

func (s oversizeAnswerLogStore) DocumentsInWindow(context.Context, graph.Status, graph.Scope, int, graph.DateWindow) ([]graph.Document, error) {
	return nil, errors.New(strings.Repeat("x", toolResultCap+1))
}

func TestAgentAskLogAnswerOversizeResult(t *testing.T) {
	logs := captureAskLogs(t)
	store := &answerHTTPStore{answerTestStore: &answerTestStore{}}
	s, stub := newAnswerHTTPServer(t, store, 2, toolCallReply("first", "list_documents", "{}"), contentReply("Finished."))
	s.store = oversizeAnswerLogStore{store}
	s.cfg.Agent.Log = config.AgentLogFull
	rr := postResponse(s, fullResponseInput)
	calls := logRecords(t, logs.String(), "agent tool call")
	if rr.Code != 200 || len(calls) != 1 {
		t.Fatalf("status = %d, tool lines = %d", rr.Code, len(calls))
	}
	msgs := requestMessages(t, stub.requests[1])
	const wantResult = `{"error":"tool result exceeds the answer result budget; narrow the query"}`
	if msgs[len(msgs)-1]["content"] != wantResult || calls[0]["result_bytes"].(float64) <= toolResultCap {
		t.Fatalf("wrong provider result or original size = %v", calls[0]["result_bytes"])
	}
	wantLogFields(t, calls[0], map[string]any{"transcript_truncated": true, "result": wantResult})
}

func TestAgentAskLogFinalOutcomes(t *testing.T) {
	forAskViews(t, testAgentAskLogFinalOutcomes)
}

func testAgentAskLogFinalOutcomes(t *testing.T, view bool) {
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
			s.cfg.Agent.AskView = view
			s.llm.backoff = nil
			rr := postAsk(t, s.AskHandler(), `{"question":"Find lamps."}`)
			records := logRecords(t, logs.String(), "agent ask")
			if rr.Code != 200 || len(records) != 1 {
				t.Fatalf("status = %d, ask lines = %d", rr.Code, len(records))
			}
			wantLogFields(t, records[0], map[string]any{"outcome": tc.outcome, "answer": tc.raw})
			if tc.outcome != "truncated" && !strings.Contains(rr.Body.String(), NoAnswerText) {
				t.Error("empty or failed turns must use the text answer fallback")
			}
		})
	}
}

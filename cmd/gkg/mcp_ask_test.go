package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alessiosavi/go-knowledge-graph/internal/chunkread"
	"github.com/alessiosavi/go-knowledge-graph/internal/config"
	"github.com/alessiosavi/go-knowledge-graph/internal/graph/graphtest"
	"github.com/alessiosavi/go-knowledge-graph/internal/obs"
	mcpgo "github.com/modelcontextprotocol/go-sdk/mcp"
)

func callHTTPAsk(t *testing.T, cfg config.Config, opts *mcpgo.ClientOptions, token string) *mcpgo.CallToolResult {
	t.Helper()
	server := httptest.NewServer(newAPIServer(nil, cfg, nil, nil, nil, nil).Handler())
	t.Cleanup(server.Close)
	return callHTTPAskOn(t, server, map[string]any{"question": "Who is Ada?", "domain": "history"}, opts, token)
}

func callHTTPAskOn(t *testing.T, server *httptest.Server, args map[string]any, opts *mcpgo.ClientOptions, token string) *mcpgo.CallToolResult {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	client := mcpgo.NewClient(&mcpgo.Implementation{Name: "gkg-test"}, opts)
	session, err := client.Connect(ctx, &mcpgo.StreamableClientTransport{
		Endpoint: server.URL + "/mcp", HTTPClient: server.Client(),
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close() })
	params := &mcpgo.CallToolParams{Name: "ask", Arguments: args}
	if token != "" {
		params.SetProgressToken(token)
	}
	res, err := session.CallTool(ctx, params)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func TestHTTPMCPAskIncludesSubdomains(t *testing.T) {
	f := graphtest.DomainScope(t)
	f.Link()
	first, second := f.Documents[f.First]+"-c0", f.Documents[f.Second]+"-c0"
	args := fmt.Sprintf(`{"ids":[%q,%q],"with_products":false}`, first, second)
	line := fmt.Sprintf("Domain scope: %s (includes subdomains: %s, %s).", f.Parent, f.First, f.Second)
	var turns atomic.Int32
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(r.Body)
		if err != nil || !strings.Contains(string(raw), line) {
			t.Errorf("provider request did not contain %q: %v", line, err)
		}
		w.Header().Set("Content-Type", "application/json")
		switch turns.Add(1) {
		case 1:
			_, _ = fmt.Fprintf(w, `{"choices":[{"message":{"tool_calls":[{"id":"read","type":"function","function":{"name":"get_chunks","arguments":%q}}]}}]}`, args)
		case 2:
			_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"Both sources report the same finding."}}]}`)
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	t.Cleanup(provider.Close)
	cfg := config.Config{}
	cfg.Agent.Enabled = true
	cfg.Agent.BaseURL = provider.URL
	server := httptest.NewServer(newAPIServer(nil, cfg, f.Store, nil, nil, nil).Handler())
	t.Cleanup(server.Close)
	res := callHTTPAskOn(t, server, map[string]any{
		"question": "What do the sources say?", "domain": f.Parent, "include_evidence": true,
	}, nil, "")
	raw, err := json.Marshal(res.StructuredContent)
	if err != nil || res.IsError {
		t.Fatalf("MCP ask failed: %v, %+v", err, res)
	}
	var out struct {
		Evidence []struct{ Result chunkread.Result }
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	if len(out.Evidence) != 1 || turns.Load() != 2 {
		t.Fatalf("MCP ask result = %s, provider turns = %d", raw, turns.Load())
	}
	chunks := out.Evidence[0].Result.Chunks
	if len(chunks) != 2 || chunks[0].ID != first || chunks[1].ID != second {
		t.Fatalf("MCP ask evidence = %s", raw)
	}
}

type mcpAskLogRecord struct {
	Message string `json:"msg"`
	ID      string `json:"ask_id"`
	Route   string `json:"route"`
	Step    int    `json:"step"`
	Tool    string `json:"tool"`
}

type mcpAskLogSink chan mcpAskLogRecord

func (sink mcpAskLogSink) Write(data []byte) (int, error) {
	var record mcpAskLogRecord
	if err := json.Unmarshal(data, &record); err != nil {
		return 0, err
	}
	if record.ID != "" {
		select {
		case sink <- record:
		default:
			return 0, fmt.Errorf("MCP ask log sink is full")
		}
	}
	return len(data), nil
}

func TestHTTPMCPAskRunsAgent(t *testing.T) {
	logs := make(mcpAskLogSink, 8)
	previous := slog.Default()
	slog.SetDefault(obs.LogTo(logs))
	t.Cleanup(func() { slog.SetDefault(previous) })
	var turns atomic.Int32
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Stream   bool
			Messages []struct{ Role, Content string }
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode provider request: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if req.Stream || len(req.Messages) < 2 || !strings.Contains(req.Messages[0].Content, "Domain scope: history") {
			t.Error("ask should send a non-streaming provider request with the scoped prompt")
		}
		w.Header().Set("Content-Type", "application/json")
		switch turns.Add(1) {
		case 1:
			_, _ = io.WriteString(w, `{"choices":[{"message":{"tool_calls":[
				{"id":"one","type":"function","function":{"name":"search","arguments":"{\"query\":\"Ada\"}"}},
				{"id":"two","type":"function","function":{"name":"get_entity","arguments":"{\"name\":\"Ada\"}"}}
			]}}]}`)
		case 2:
			_, _ = io.WriteString(w, `{"choices":[{"message":{"tool_calls":[
				{"id":"three","type":"function","function":{"name":"get_chunks","arguments":"{\"ids\":[\"ada-c0\"]}"}}
			]}}]}`)
		case 3:
			_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"**Ada Lovelace.** [[ada-c0]]"}}]}`)
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	t.Cleanup(provider.Close)
	cfg := config.Config{}
	cfg.Agent.Enabled = true
	cfg.Agent.Stream = true
	cfg.Agent.BaseURL = provider.URL
	cfg.Limits.ReadTimeoutMS = 1
	updates := make(chan *mcpgo.ProgressNotificationParams, 4)
	res := callHTTPAsk(t, cfg, &mcpgo.ClientOptions{
		ProgressNotificationHandler: func(_ context.Context, req *mcpgo.ProgressNotificationClientRequest) {
			updates <- req.Params
		},
	}, "http-ask")
	raw, err := json.Marshal(res.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	if res.IsError || string(raw) != `{"answer":"**Ada Lovelace.**","steps":2}` || turns.Load() != 3 {
		t.Fatalf("ask result = %s, error = %t, provider turns = %d", raw, res.IsError, turns.Load())
	}
	if len(res.Content) != 1 {
		t.Fatalf("ask returned %d content objects, want one", len(res.Content))
	}
	if content, ok := res.Content[0].(*mcpgo.TextContent); !ok || content.Text != "**Ada Lovelace.**" {
		t.Errorf("ask text = %+v, want the projected answer", res.Content[0])
	}
	if len(logs) != 4 {
		t.Fatalf("want 3 tool call records and 1 terminal record, got %d", len(logs))
	}
	first := <-logs
	want := []mcpAskLogRecord{
		{Message: "agent tool call", ID: first.ID, Route: "mcp_ask", Step: 1, Tool: "search"},
		{Message: "agent tool call", ID: first.ID, Route: "mcp_ask", Step: 1, Tool: "get_entity"},
		{Message: "agent tool call", ID: first.ID, Route: "mcp_ask", Step: 2, Tool: "get_chunks"},
		{Message: "agent ask", ID: first.ID, Route: "mcp_ask"},
	}
	for i, got := range []mcpAskLogRecord{first, <-logs, <-logs, <-logs} {
		if got != want[i] {
			t.Errorf("log record %d = %+v, want %+v", i, got, want[i])
		}
	}
	timer := time.NewTimer(2 * time.Second)
	defer timer.Stop()
	for i, tool := range []string{"search", "get_chunks"} {
		select {
		case update := <-updates:
			if update.Progress != float64(i+1) || update.Message != tool || update.ProgressToken != "http-ask" {
				t.Errorf("step %d progress = %+v, want %s", i+1, update, tool)
			}
		case <-timer.C:
			t.Fatalf("no progress received for %s", tool)
		}
	}
}

func TestHTTPMCPAskView(t *testing.T) {
	for _, view := range []bool{false, true} {
		t.Run(fmt.Sprint(view), func(t *testing.T) {
			provider, script := startAgentEvalProvider(t, func(w http.ResponseWriter, n int, req agentEvalWireRequest) {
				switch n {
				case 0:
					agentEvalReply(w, "", agentEvalTool("first", "search", `{"query":"synthetic"}`),
						agentEvalTool("second", "get_chunks", `{"ids":["fixture-c0"]}`))
				case 1:
					agentEvalReply(w, "", agentEvalTool("third", "list_documents", "{}"))
				case 2:
					agentEvalReply(w, "A fixture [[fixture-c0]].")
				default:
					t.Error("unexpected model request")
				}
			})
			cfg := config.Config{Agent: config.AgentConfig{Enabled: true, AskView: view, BaseURL: provider.URL}}
			progress := make(chan string, 3)
			result := callHTTPAsk(t, cfg, &mcpgo.ClientOptions{
				ProgressNotificationHandler: func(_ context.Context, req *mcpgo.ProgressNotificationClientRequest) {
					progress <- fmt.Sprintf("%g:%s", req.Params.Progress, req.Params.Message)
				},
			}, "fixture")
			fields, err := json.Marshal(result.StructuredContent)
			if result.IsError || err != nil || string(fields) != `{"answer":"A fixture.","steps":2}` {
				t.Fatalf("MCP reply = %s (%v)", fields, err)
			}
			for _, want := range []string{"1:search", "2:list_documents"} {
				select {
				case got := <-progress:
					if got != want {
						t.Fatalf("progress = %q, want %q", got, want)
					}
				case <-time.After(time.Second):
					t.Fatalf("missing progress %q", want)
				}
			}
			requests := script.sent()
			if len(requests) != 3 || slices.ContainsFunc(requests[0].Tools, func(tool json.RawMessage) bool { return strings.Contains(string(tool), `"cypher"`) }) == view {
				t.Fatalf("MCP provider tool set did not follow ask view=%t (%d requests)", view, len(requests))
			}
		})
	}
}

func TestHTTPMCPAskAgentErrors(t *testing.T) {
	const key = "synthetic-secret-key"
	for _, tc := range []struct {
		name, want string
	}{
		{"provider", "the agent provider rejected the request (HTTP 401)"},
		{"timeout", "the agent timed out before answering"},
	} {
		for _, view := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/%t", tc.name, view), func(t *testing.T) {
				release := make(chan struct{})
				provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					_, _ = io.Copy(io.Discard, r.Body)
					if tc.name == "timeout" {
						select {
						case <-release:
						case <-r.Context().Done():
						}
						return
					}
					w.WriteHeader(http.StatusUnauthorized)
					_, _ = fmt.Fprintf(w, "Request to http://%s%s rejected, credential: %s", r.Host, r.URL.Path, key)
				}))
				t.Cleanup(provider.Close)
				defer close(release)
				cfg := config.Config{}
				cfg.Agent.Enabled = true
				cfg.Agent.BaseURL = provider.URL
				cfg.Agent.APIKey = key
				cfg.Agent.AskView = view
				cfg.Agent.TimeoutS = 1
				res := callHTTPAsk(t, cfg, nil, "")
				if !res.IsError || len(res.Content) != 1 {
					t.Fatalf("ask returned %+v, want a tool error", res)
				}
				msg, ok := res.Content[0].(*mcpgo.TextContent)
				if !ok || msg.Text != tc.want {
					t.Errorf("error = %+v, want %q", res.Content[0], tc.want)
				}
			})
		}
	}
}

package agent

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/alessiosavi/go-knowledge-graph/internal/conversation"
	"github.com/alessiosavi/go-knowledge-graph/internal/graph"
)

func askSummary(t *testing.T, logs, id string) map[string]any {
	t.Helper()
	var matching []map[string]any
	for _, line := range logRecords(t, logs, "agent ask") {
		if line["ask_id"] == id {
			matching = append(matching, line)
		}
	}
	if id == "" || len(matching) != 1 {
		t.Fatalf("ask ID %q matched %d summary lines", id, len(matching))
	}
	return matching[0]
}

func checkAskSummaryGolden(t *testing.T, name string, line map[string]any) {
	t.Helper()
	fields := map[string]any{}
	for _, key := range []string{
		"msg", "route", "outcome", "kind", "http_status", "failure_class", "delivery",
		"supplied_history_turns", "replayed_turns", "history_sha256", "context_product_ids",
		"cards", "dropped_markers", "warnings", "usage",
	} {
		if value, ok := line[key]; ok {
			fields[key] = value
		}
	}
	got, err := json.Marshal(fields)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join("..", "obs", "testdata", "agent_ask_"+name+".golden")
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != strings.TrimSpace(string(want)) {
		t.Errorf("summary mismatch\ngot  %s\nwant %s", got, want)
	}
}

func TestAgentAskLogResponseSummaryLifecycle(t *testing.T) {
	logs := captureAskLogs(t)
	const productID = "fixture.invalid:item-1"
	const history = "https://demo:fixture-history-token@fixture.invalid/private"
	const usage = `{"prompt_tokens":10,"completion_tokens":2,"total_tokens":12}`
	card := answerCard(productID, "item-1")
	card.Store = "fixture.invalid"
	store := &answerHTTPStore{
		answerTestStore: &answerTestStore{productSearchToolStore: &productSearchToolStore{
			products: func(context.Context, string, string, int) ([]graph.Product, error) {
				return []graph.Product{card.Product}, nil
			},
		}},
		cards: graph.ProductCards{Cards: map[string]graph.ProductCard{productID: card}},
		domains: func(context.Context, string) (bool, []string, error) {
			return true, []string{card.Store}, nil
		},
	}
	s, _ := newAnswerHTTPServer(t, store, 2,
		withResponseUsage(toolCallReply("c1", "search", `{"query":"fixture","kind":"product"}`), usage),
		stubResponse{status: http.StatusOK, body: `{"choices":[{"message":{"content":"Fixture output [[` + productID + `]] [[fixture.invalid:missing]]."},"finish_reason":"length"}],"usage":` + usage + `}`},
		withResponseUsage(contentReply("Fixture continuation."), usage),
	)
	s.SetConversationStore(conversation.NewMemory(conversation.MemoryOptions{}))
	h := responseStateHTTP(s)
	const input = `{"input":"Fixture input","domain":"catalog"`
	create := doReq(t, h, http.MethodPost, responseTestPath, input+
		`,"context":{"product_ids":["`+productID+`"],"history":[{"role":"user","text":"`+history+`"}]}}`, nil)
	id := responseID(t, checkResponse(t, create))
	checkAskSummaryGolden(t, "create", askSummary(t, logs.String(), id))

	path := responseTestPath + "/" + id
	get := doReq(t, h, http.MethodGet, path, "", nil)
	expectAnswerHTTP(t, get, http.StatusOK, "", "")
	checkAskSummaryGolden(t, "get", askSummary(t, logs.String(), get.Header().Get(askIDHeaderTest)))

	next := doReq(t, h, http.MethodPost, responseTestPath, input+`,"previous_response_id":"`+id+`"}`, nil)
	nextID := responseID(t, checkResponse(t, next))
	wantLogFields(t, askSummary(t, logs.String(), nextID), map[string]any{
		"supplied_history_turns": float64(0), "replayed_turns": float64(3), "history_sha256": "",
	})
	if strings.Contains(logs.String(), "fixture-history-token") {
		t.Error("history appeared in logs")
	}

	deleted := doReq(t, h, http.MethodDelete, path, "", nil)
	expectAnswerHTTP(t, deleted, http.StatusNoContent, "", "")
	checkAskSummaryGolden(t, "delete", askSummary(t, logs.String(), deleted.Header().Get(askIDHeaderTest)))

	missing := doReq(t, h, http.MethodGet, path, "", nil)
	expectAnswerHTTP(t, missing, http.StatusNotFound, "response_not_found", "")
	wantLogFields(t, askSummary(t, logs.String(), missing.Header().Get(askIDHeaderTest)), map[string]any{
		"kind": "get", "http_status": float64(404), "failure_class": "response_not_found",
	})
}

func TestAgentAskLogValidationBoundaries(t *testing.T) {
	logs := captureAskLogs(t)
	s, _ := newAnswerHTTPServer(t, answerJourneyStore(), 1)
	s.cfg.Server.APIKey = "fixture-auth"
	h := responseStateHTTP(s)
	bearer := map[string]string{"Authorization": "Bearer " + s.cfg.Server.APIKey}
	for _, tc := range []struct {
		name, body, class string
		headers           map[string]string
		status            int
	}{
		{"unauthorized", `{"input":"Fixture input","domain":"catalog"}`, "unauthorized", nil, http.StatusUnauthorized},
		{"undecodable", `{"input":"Fixture input","domain":`, "invalid_request", bearer, http.StatusBadRequest},
		{"invalid request", `{"domain":"catalog"}`, "invalid_request", bearer, http.StatusBadRequest},
		{"invalid context", `{"input":"Fixture input","domain":"catalog","context":{"history":[{"role":"unknown","text":"Fixture history"}]}}`, "invalid_context", bearer, http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs.Reset()
			rr := doReq(t, h, http.MethodPost, responseTestPath, tc.body, tc.headers)
			expectAnswerHTTP(t, rr, tc.status, tc.class, "")
			switch tc.name {
			case "unauthorized", "undecodable":
				if got := logRecords(t, logs.String(), "agent ask"); len(got) != 0 {
					t.Errorf("summary lines = %d, want zero", len(got))
				}
			case "invalid request":
				checkAskSummaryGolden(t, "create_invalid", askSummary(t, logs.String(), rr.Header().Get(askIDHeaderTest)))
			case "invalid context":
				wantLogFields(t, askSummary(t, logs.String(), rr.Header().Get(askIDHeaderTest)), map[string]any{
					"kind": "create", "http_status": float64(400), "failure_class": "invalid_context",
					"supplied_history_turns": float64(1),
				})
			}
		})
	}
}

func TestAgentAskLogNegotiatedStreamTerminalError(t *testing.T) {
	logs := captureAskLogs(t)
	stub := newLLMStub(t).withStream(sseError("fixture failure"))
	cfg := enabledCfg(stub.srv.URL)
	cfg.Agent.Stream = true
	s := NewServer(cfg, nil, nil)
	s.llm.backoff = nil
	rr := doReq(t, s.AskHandler(), http.MethodPost, "/v1/agent/ask", `{"question":"Fixture input"}`,
		map[string]string{"Accept": askSSE})
	events := parseSSE(t, rr.Body.String())
	if rr.Code != http.StatusOK || len(events) != 3 || events[2].name != "error" {
		t.Fatalf("status = %d, events = %v", rr.Code, events)
	}
	checkAskSummaryGolden(t, "sse_terminal_error", askSummary(t, logs.String(), rr.Header().Get(askIDHeaderTest)))
}

func TestAgentAskLogDeliveryAndUsage(t *testing.T) {
	const usage = `{"prompt_tokens":10,"completion_tokens":2,"total_tokens":12}`
	for _, tc := range []struct{ route, delivery string }{
		{"ask", "json"}, {"answer", "json"}, {"ask", "sse"}, {"ask/stream", "sse"},
	} {
		t.Run(tc.route+"/"+tc.delivery, func(t *testing.T) {
			logs := captureAskLogs(t)
			s, stub := newAnswerHTTPServer(t, answerJourneyStore(), 1, withResponseUsage(contentReply("Fixture output."), usage))
			h := s.AskHandler()
			headers := map[string]string{}
			if tc.delivery == "sse" {
				s.cfg.Agent.Stream = true
				stub.withStream(sseContent("Fixture output."), "data: {\"usage\":"+usage+"}\n\n", sseDone)
				headers["Accept"] = askSSE
			}
			switch tc.route {
			case "answer":
				h = s.AnswerHandler()
			case "ask/stream":
				h = s.StreamHandler()
			}
			rr := doReq(t, h, http.MethodPost, "/v1/agent/"+tc.route, `{"question":"Fixture input","domain":"catalog"}`, headers)
			if rr.Code != http.StatusOK {
				t.Fatalf("status = %d, body = %s", rr.Code, rr.Body)
			}
			line := askSummary(t, logs.String(), rr.Header().Get(askIDHeaderTest))
			wantLogFields(t, line, map[string]any{
				"kind": "create", "delivery": tc.delivery, "http_status": float64(200), "failure_class": "",
			})
			want := map[string]any{"prompt": float64(10), "completion": float64(2), "total": float64(12), "estimated": false}
			if !reflect.DeepEqual(line["usage"], want) {
				t.Errorf("usage = %v, want %v", line["usage"], want)
			}
		})
	}
}

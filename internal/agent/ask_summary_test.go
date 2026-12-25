package agent

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/alessiosavi/go-knowledge-graph/internal/api"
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
		"cards", "alternatives", "dropped_markers", "warnings", "usage", "provider_model", "counts",
	} {
		if value, ok := line[key]; ok {
			fields[key] = value
		}
	}
	for _, key := range []string{"engine", "prompts_sha256", "tools_sha256"} {
		value, _ := line[key].(string)
		if digest, err := hex.DecodeString(value); err != nil || len(digest) != 32 {
			t.Fatalf("%s = %q, want a SHA-256 digest", key, value)
		}
		fields[key] = "fixture-sha256"
	}
	if build, _ := line["build"].(string); build == "" {
		t.Fatal("ask summary has no build")
	}
	fields["build"] = "fixture-build"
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
	forAskViews(t, testAgentAskLogValidationBoundaries)
}

func testAgentAskLogValidationBoundaries(t *testing.T, view bool) {
	logs := captureAskLogs(t)
	s, _ := newAnswerHTTPServer(t, answerJourneyStore(), 1)
	s.cfg.Agent.AskView = view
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

func TestAgentAskLogEarlyRejections(t *testing.T) {
	forAskViews(t, testAgentAskLogEarlyRejections)
}

func testAgentAskLogEarlyRejections(t *testing.T, view bool) {
	for _, tc := range []struct {
		name, path, accept, route, failure string
		status                             int
		handler                            func(*Server) http.Handler
	}{
		{"ask disabled", "/v1/agent/ask", askJSON, "ask", "agent_disabled", http.StatusNotImplemented, (*Server).AskHandler},
		{"responses disabled", responseTestPath, askJSON, "responses", "agent_disabled", http.StatusNotImplemented, (*Server).ResponsesHandler},
		{"negotiated stream disabled", "/v1/agent/ask", askSSE, "ask", "agent_disabled", http.StatusNotImplemented, (*Server).AskHandler},
		{"unacceptable accept", "/v1/agent/ask", "text/plain", "ask", "not_acceptable", http.StatusNotAcceptable, (*Server).AskHandler},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureAskLogs(t)
			s := newAskSummaryServer(t, 1)
			s.cfg.Agent.AskView = view
			s.cfg.Server.APIKey = "fixture-auth"
			s.cfg.Agent.Enabled = tc.status == http.StatusNotAcceptable
			rest := api.NewServer(s.cfg, nil, nil)
			rest.Mount("POST "+tc.path, tc.handler(s))
			h := rest.Handler()
			body := `{"question":"Fixture input","domain":"catalog"}`
			if tc.route == "responses" {
				body = `{"input":"Fixture input","domain":"catalog"}`
			}
			headers := map[string]string{"Accept": tc.accept}

			unauthorized := doReq(t, h, http.MethodPost, tc.path, body, headers)
			expectAnswerHTTP(t, unauthorized, http.StatusUnauthorized, "unauthorized", "")
			if got := logRecords(t, logs.String(), "agent ask"); len(got) != 0 {
				t.Errorf("unauthorized summary lines = %d, want zero", len(got))
			}

			headers["Authorization"] = "Bearer " + s.cfg.Server.APIKey
			rr := doReq(t, h, http.MethodPost, tc.path, body, headers)
			expectAnswerHTTP(t, rr, tc.status, tc.failure, "")
			wantLogFields(t, askSummary(t, logs.String(), rr.Header().Get(askIDHeaderTest)), map[string]any{
				"route": tc.route, "kind": "create", "delivery": "json", "http_status": float64(tc.status),
				"failure_class": tc.failure, "outcome": "error", "question": "",
			})

			if tc.status == http.StatusNotImplemented {
				logs.Reset()
				s.cfg.Agent.Enabled = true
				badJSON := doReq(t, h, http.MethodPost, tc.path, `{`, headers)
				expectAnswerHTTP(t, badJSON, http.StatusBadRequest, "", "")
				if got := logRecords(t, logs.String(), "agent ask"); len(got) != 0 {
					t.Errorf("undecodable summary lines = %d, want zero", len(got))
				}
			}
		})
	}
}

func TestAgentAskLogNegotiatedStreamTerminalError(t *testing.T) {
	forAskViews(t, testAgentAskLogNegotiatedStreamTerminalError)
}

func testAgentAskLogNegotiatedStreamTerminalError(t *testing.T, view bool) {
	logs := captureAskLogs(t)
	stub := newLLMStub(t).withStream(sseError("fixture failure"))
	cfg := enabledCfg(stub.srv.URL)
	cfg.Agent.Stream = true
	s := NewServer(cfg, nil, nil)
	s.cfg.Agent.AskView = view
	s.llm.backoff = nil
	rr := doReq(t, s.AskHandler(), http.MethodPost, "/v1/agent/ask", `{"question":"Fixture input"}`,
		map[string]string{"Accept": askSSE})
	events := parseSSE(t, rr.Body.String())
	if rr.Code != http.StatusOK || len(events) != 3 || events[2].name != "error" {
		t.Fatalf("status = %d, events = %v", rr.Code, events)
	}
	golden := "sse_terminal_error"
	if view {
		golden = "sse_terminal_error_ask_view"
	}
	checkAskSummaryGolden(t, golden, askSummary(t, logs.String(), rr.Header().Get(askIDHeaderTest)))
}

func TestAgentAskLogDeliveryAndUsage(t *testing.T) {
	forAskViews(t, testAgentAskLogDeliveryAndUsage)
}

func testAgentAskLogDeliveryAndUsage(t *testing.T, view bool) {
	const usage = `{"prompt_tokens":10,"completion_tokens":2,"total_tokens":12}`
	for _, tc := range []struct{ route, delivery string }{
		{"ask", "json"}, {"responses", "json"}, {"ask", "sse"},
	} {
		t.Run(tc.route+"/"+tc.delivery, func(t *testing.T) {
			logs := captureAskLogs(t)
			s, stub := newAnswerHTTPServer(t, answerJourneyStore(), 1, withResponseUsage(contentReply("Fixture output."), usage))
			s.cfg.Agent.AskView = view
			h := s.AskHandler()
			headers := map[string]string{}
			if tc.delivery == "sse" {
				s.cfg.Agent.Stream = true
				stub.withStream(sseContent("Fixture output."), "data: {\"usage\":"+usage+"}\n\n", sseDone)
				headers["Accept"] = askSSE
			}
			body := `{"question":"Fixture input","domain":"catalog"}`
			if tc.route == "responses" {
				h = s.ResponsesHandler()
				body = `{"input":"Fixture input","domain":"catalog","store":false}`
			}
			rr := doReq(t, h, http.MethodPost, "/v1/agent/"+tc.route, body, headers)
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

func newAskSummaryServer(t *testing.T, steps int, replies ...string) *Server {
	t.Helper()
	cfg := enabledCfg("http://fixture.invalid")
	cfg.Agent.AnswerEnabled = true
	cfg.Agent.Stream = true
	cfg.Agent.MaxSteps = steps
	s := NewServer(cfg, nil, nil)
	s.store = answerJourneyStore()
	s.llm.backoff = nil
	s.llm.http.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) {
		if len(replies) == 0 {
			t.Error("unexpected provider request")
			return nil, io.ErrUnexpectedEOF
		}
		reply := replies[0]
		replies = replies[1:]
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(reply))}, nil
	})
	return s
}

func TestAgentAskLogContextProductURLCredentials(t *testing.T) {
	logs := captureAskLogs(t)
	s := newAskSummaryServer(t, 1, contentReply("A lamp.").body)
	s.cfg.Server.APIKey = "fixture-review-bearer"
	const id = "shop.example:https://user:fixture-product-password@fixture.invalid/private?api_key=fixture-product-token&sku=12"
	rr := doReq(t, responseStateHTTP(s), http.MethodPost, responseTestPath,
		responseBody(`,"context":{"product_ids":["`+id+`"]}`),
		map[string]string{"Authorization": "Bearer " + s.cfg.Server.APIKey})
	expectAnswerHTTP(t, rr, http.StatusOK, "", "")
	line := askSummary(t, logs.String(), rr.Header().Get(askIDHeaderTest))
	const safeID = "[redacted-id]"
	if got := line["context_product_ids"]; !reflect.DeepEqual(got, []any{safeID}) {
		t.Errorf("context_product_ids = %v, want [%s]", got, safeID)
	}
}

func TestAgentAskLogEchoedHistoryURLCredentials(t *testing.T) {
	logs := captureAskLogs(t)
	const token = "fixture-history-echo-credential"
	const history = "https://user:" + token + "@fixture.invalid/private"
	s := newAskSummaryServer(t, 1, contentReply("See <"+history+"> for details.").body)
	rr := postResponse(s, responseBody(`,"context":{"history":[{"role":"user","text":"`+history+`"}]}`))
	expectAnswerHTTP(t, rr, http.StatusOK, "", "")
	if !strings.Contains(rr.Body.String(), token) {
		t.Fatal("response changed the provider's echoed URL")
	}
	line := askSummary(t, logs.String(), rr.Header().Get(askIDHeaderTest))
	if line["history_sha256"] == "" {
		t.Fatal("missing history digest")
	}
	wantLogFields(t, line, map[string]any{
		"answer": "See <https://user:REDACTED@fixture.invalid/private> for details.",
	})
}

func TestAgentAskLogReturnedAlternatives(t *testing.T) {
	logs := captureAskLogs(t)
	retrieval := toolCallsReply(
		scriptedCall{"c1", "search", lampSearch},
		scriptedCall{"open", "get_product", `{"id":"a"}`},
	).body
	final := contentReply("An alternative [[!alt:" + lampA + "]].").body
	s := newAskSummaryServer(t, 2, retrieval, final, retrieval, final)
	s.SetConversationStore(conversation.NewMemory(conversation.MemoryOptions{}))
	h := responseStateHTTP(s)
	const included = `,"include":["alternatives"]`
	created := doReq(t, h, http.MethodPost, responseTestPath, responseBody(included), nil)
	path := responseTestPath + "/" + responseID(t, checkResponse(t, created))
	fetched := doReq(t, h, http.MethodGet, path+"?include=alternatives", "", nil)
	withoutInclude := doReq(t, h, http.MethodPost, responseTestPath, validResponseInput, nil)
	for _, tc := range []struct {
		name string
		rr   *httptest.ResponseRecorder
		want []any
	}{
		{"create", created, []any{lampA}},
		{"get", fetched, []any{lampA}},
		{"create without include", withoutInclude, []any{}},
		{"get without include", doReq(t, h, http.MethodGet, path, "", nil), []any{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			expectAnswerHTTP(t, tc.rr, http.StatusOK, "", "")
			var body struct {
				Alternatives []struct {
					ProductID string `json:"product_id"`
				} `json:"alternatives"`
			}
			if err := json.Unmarshal(tc.rr.Body.Bytes(), &body); err != nil {
				t.Fatal(err)
			}
			returned := make([]any, 0, len(body.Alternatives))
			for _, alternative := range body.Alternatives {
				returned = append(returned, alternative.ProductID)
			}
			if !reflect.DeepEqual(returned, tc.want) {
				t.Fatalf("returned alternatives = %v, want %v", returned, tc.want)
			}
			line := askSummary(t, logs.String(), tc.rr.Header().Get(askIDHeaderTest))
			if !reflect.DeepEqual(line["cards"], []any{}) || !reflect.DeepEqual(line["alternatives"], tc.want) {
				t.Errorf("cards = %v, alternatives = %v, want [] and %v", line["cards"], line["alternatives"], tc.want)
			}
		})
	}
}

func TestAgentAskLogDuplicateStreamUsage(t *testing.T) {
	forAskViews(t, testAgentAskLogDuplicateStreamUsage)
}

func testAgentAskLogDuplicateStreamUsage(t *testing.T, view bool) {
	logs := captureAskLogs(t)
	s := newAskSummaryServer(t, 1, sseContent("A lamp.")+
		"data: {\"usage\":{\"prompt_tokens\":10},\"usage\":{\"prompt_tokens\":20,\"completion_tokens\":2}}\n\n"+sseDone)
	s.cfg.Agent.AskView = view
	rr := doReq(t, s.AskHandler(), http.MethodPost, "/v1/agent/ask", `{"question":"Find lamps."}`,
		map[string]string{"Accept": askSSE})
	events := parseSSE(t, rr.Body.String())
	if rr.Code != 200 || events[len(events)-1].name != "done" {
		t.Fatalf("status %d or terminal events %v", rr.Code, events)
	}
	line := askSummary(t, logs.String(), rr.Header().Get(askIDHeaderTest))
	if line["usage"].(map[string]any)["estimated"] != true {
		t.Errorf("ambiguous duplicate stream usage logged as measured: %v", line["usage"])
	}
}

func TestAgentAskLogProviderErrorUsage(t *testing.T) {
	forAskViews(t, testAgentAskLogProviderErrorUsage)
}

func testAgentAskLogProviderErrorUsage(t *testing.T, view bool) {
	const usage = `{"prompt_tokens":10,"completion_tokens":2}`
	for _, tc := range []struct {
		name, accept, reply string
		status              int
	}{
		{"SSE before error", askSSE, sseContent("A lamp.") + "data: {\"usage\":" + usage + "}\n\n" + sseError("fixture failure"), http.StatusOK},
		{"SSE alongside error", askSSE, "data: {\"usage\":" + usage + ",\"error\":{\"message\":\"fixture failure\"}}\n\n", http.StatusOK},
		{"JSON alongside error", "application/json", `{"usage":` + usage + `,"error":{"message":"fixture failure"}}`, http.StatusBadGateway},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureAskLogs(t)
			s := newAskSummaryServer(t, 1, tc.reply)
			s.cfg.Agent.AskView = view
			rr := doReq(t, s.AskHandler(), http.MethodPost, "/v1/agent/ask", `{"question":"Find lamps."}`,
				map[string]string{"Accept": tc.accept})
			if rr.Code != tc.status {
				t.Fatalf("status = %d, want %d", rr.Code, tc.status)
			}
			if tc.accept == askSSE {
				events := parseSSE(t, rr.Body.String())
				if events[len(events)-1].name != "error" {
					t.Fatalf("terminal events = %v", events)
				}
			}
			line := askSummary(t, logs.String(), rr.Header().Get(askIDHeaderTest))
			want := map[string]any{"prompt": float64(10), "completion": float64(2), "total": float64(12), "estimated": false}
			if !reflect.DeepEqual(line["usage"], want) {
				t.Errorf("usage = %v, want %v", line["usage"], want)
			}
		})
	}
}

func TestAgentAskLogRetryUsagePreservesResponse(t *testing.T) {
	forAskViews(t, testAgentAskLogRetryUsagePreservesResponse)
}

func testAgentAskLogRetryUsagePreservesResponse(t *testing.T, view bool) {
	logs := captureAskLogs(t)
	const failed = `{"usage":{"prompt_tokens":10,"completion_tokens":2},"error":{"message":"fixture failure"}}`
	const accepted = `{"prompt_tokens":20,"completion_tokens":3}`
	s := newAskSummaryServer(t, 1, failed, withResponseUsage(contentReply("A lamp."), accepted).body)
	s.cfg.Agent.AskView = view
	s.llm.backoff = []time.Duration{0}
	rr := postResponse(s, responseBody(`,"include":["usage"]`))
	expectAnswerHTTP(t, rr, http.StatusOK, "", "")
	var body struct {
		Usage responseUsage `json:"usage"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if got := body.Usage; got.InputTokens != 20 || got.OutputTokens != 3 || got.TotalTokens != 23 || got.Estimated {
		t.Errorf("response usage = %+v, want measured usage from the accepted attempt", got)
	}
	line := askSummary(t, logs.String(), rr.Header().Get(askIDHeaderTest))
	want := map[string]any{"prompt": float64(30), "completion": float64(5), "total": float64(35), "estimated": false}
	if !reflect.DeepEqual(line["usage"], want) {
		t.Errorf("summary usage = %v, want %v", line["usage"], want)
	}
}

func TestAgentAskLogJSONWriteFailure(t *testing.T) {
	forAskViews(t, testAgentAskLogJSONWriteFailure)
}

func testAgentAskLogJSONWriteFailure(t *testing.T, view bool) {
	for _, tc := range []struct {
		name, request string
		status        int
	}{
		{"answer", `{"question":"Find lamps."}`, http.StatusOK},
		{"validation error", `{"question":""}`, http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureAskLogs(t)
			s := newAskSummaryServer(t, 1, contentReply("A lamp.").body)
			s.cfg.Agent.AskView = view
			w := &failingStreamWriter{ResponseRecorder: httptest.NewRecorder(), failWriteAt: 1}
			r := httptest.NewRequest(http.MethodPost, "/v1/agent/ask", strings.NewReader(tc.request))
			s.AskHandler().ServeHTTP(w, r)
			line := askSummary(t, logs.String(), w.Header().Get(askIDHeaderTest))
			wantLogFields(t, line, map[string]any{
				"http_status": float64(tc.status), "outcome": "client_write_error", "failure_class": "client_write_error",
			})
		})
	}
}

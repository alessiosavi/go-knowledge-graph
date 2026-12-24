package agent

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/alessiosavi/go-knowledge-graph/internal/graph"
	"github.com/alessiosavi/go-knowledge-graph/internal/llmusage"
)

const validResponseInput = `{"input":"Find lamps","domain":"catalog"}`

func responseBody(fields string) string {
	return strings.TrimSuffix(validResponseInput, "}") + fields + "}"
}

func postResponse(s *Server, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPost, "/v1/agent/responses", strings.NewReader(body))
	w := httptest.NewRecorder()
	s.ResponsesHandler().ServeHTTP(w, r)
	return w
}

func TestResponsesValidation(t *testing.T) {
	s, _ := newAnswerHTTPServer(t, answerJourneyStore(), 1)
	s.cfg.Agent.MaxToolCalls = 3
	for _, tc := range []struct{ name, body, code, detail string }{
		{"missing input", `{"domain":"catalog"}`, "invalid_request", "input"},
		{"blank input", strings.Replace(validResponseInput, "Find lamps", "  ", 1), "invalid_request", "input"},
		{"long input", strings.Replace(validResponseInput, "Find lamps", strings.Repeat("é", 8001), 1), "invalid_request", "input"},
		{"missing domain", `{"input":"Find lamps"}`, "invalid_request", "domain_required"},
		{"invalid domain", strings.Replace(validResponseInput, "catalog", "CAPS!", 1), "invalid_request", "invalid_domain"},
		{"unknown domain", strings.Replace(validResponseInput, "catalog", "other", 1), "invalid_request", "unknown_domain"},
		{"top-level field", responseBody(`,"question":"legacy"`), "invalid_request", "unknown object member name"},
		{"case variant", responseBody(`,"INSTRUCTIONS":"legacy"`), "invalid_request", "unknown object member name"},
		{"duplicate field", responseBody(`,"input":"another question"`), "invalid_request", "duplicate object member name"},
		{"context field", responseBody(`,"context":{"foreign":true}`), "invalid_request", "unknown object member name"},
		{"history field", responseBody(`,"context":{"history":[{"role":"user","text":"hi","extra":1}]}`), "invalid_request", "unknown object member name"},
		{"generation field", responseBody(`,"generation":{"foreign":true}`), "invalid_request", "unknown object member name"},
		{"multiple values", validResponseInput + ` {}`, "invalid_request", "after top-level value"},
		{"instructions bytes", responseBody(`,"instructions":"` + strings.Repeat("é", 16385) + `"`), "invalid_request", "32768"},
		{"instructions mode", responseBody(`,"instructions_mode":"merge"`), "invalid_request", "append or replace"},
		{"unknown include with all", responseBody(`,"include":["all","extra"]`), "invalid_include", "extra"},
		{"bad include type", responseBody(`,"include":"all"`), "invalid_request", "include"},
		{"store true", responseBody(`,"store":true`), "store_unavailable", "stateless"},
		{"store null", responseBody(`,"store":null`), "invalid_request", "store"},
		{"previous id", responseBody(`,"previous_response_id":"ask_abc"`), "invalid_request", "not supported yet"},
		{"empty previous id", responseBody(`,"previous_response_id":""`), "invalid_request", "not supported yet"},
		{"bad max products", responseBody(`,"max_products":11`), "invalid_request", "max_products"},
		{"null max products", responseBody(`,"max_products":null`), "invalid_request", "max_products"},
		{"bad max tool calls", responseBody(`,"max_tool_calls":4`), "invalid_request", "max_tool_calls"},
		{"non-integer cap", responseBody(`,"max_tool_calls":1.5`), "invalid_request", "max_tool_calls"},
		{"invalid user", responseBody(`,"user":"a b"`), "invalid_request", "user"},
		{"empty user", responseBody(`,"user":""`), "invalid_request", "user"},
		{"invalid product scope", responseBody(`,"context":{"product_ids":["elsewhere.example:a"]}`), "invalid_context", "prefix"},
		{"invalid history", responseBody(`,"context":{"history":[{"role":"user"}]}`), "invalid_context", "text is required"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := postResponse(s, tc.body)
			expectAnswerHTTP(t, w, 400, tc.code, "")
			if !strings.Contains(w.Body.String(), tc.detail) {
				t.Errorf("details = %s, want %q", w.Body, tc.detail)
			}
		})
	}
	checkResponse(t, postResponse(s, responseBody(`,"instructions":"`+strings.Repeat("é", 16<<10)+`"`)))
	w := postResponse(s, responseBody(`,"instructions":"`+strings.Repeat("a", responseBodyCap)+`"`))
	expectAnswerHTTP(t, w, http.StatusRequestEntityTooLarge, "body_too_large", "")
}

func TestResponsesStrictDecoding(t *testing.T) {
	s, _ := newAnswerHTTPServer(t, answerJourneyStore(), 1, contentReply("A lamp."))
	for _, tc := range []struct{ name, body string }{
		{"non-JSON leading whitespace", "\u00a0" + validResponseInput},
		{"non-JSON trailing whitespace", validResponseInput + "\u00a0"},
		{"trailing data", validResponseInput + " null"},
		{"null body", "null"},
		{"input", `{"input":null,"domain":"catalog"}`},
		{"domain", `{"input":"Find lamps","domain":null}`},
		{"instructions", responseBody(`,"instructions":null`)},
		{"instructions_mode", responseBody(`,"instructions_mode":null`)},
		{"context", responseBody(`,"context":null`)},
		{"context/product_ids", responseBody(`,"context":{"product_ids":null}`)},
		{"context/product_ids/0", responseBody(`,"context":{"product_ids":[null]}`)},
		{"context/history", responseBody(`,"context":{"history":null}`)},
		{"context/history/0", responseBody(`,"context":{"history":[null]}`)},
		{"context/history/0/role", responseBody(`,"context":{"history":[{"role":null,"text":""}]}`)},
		{"context/history/0/text", responseBody(`,"context":{"history":[{"role":"user","text":null}]}`)},
		{"include", responseBody(`,"include":null`)},
		{"include/0", responseBody(`,"include":[null]`)},
		{"store", responseBody(`,"store":null`)},
		{"previous_response_id", responseBody(`,"previous_response_id":null`)},
		{"user", responseBody(`,"user":null`)},
		{"max_products", responseBody(`,"max_products":null`)},
		{"max_tool_calls", responseBody(`,"max_tool_calls":null`)},
		{"generation", responseBody(`,"generation":null`)},
		{"generation/temperature", responseBody(`,"generation":{"temperature":null}`)},
		{"generation/top_p", responseBody(`,"generation":{"top_p":null}`)},
		{"generation/top_k", responseBody(`,"generation":{"top_k":null}`)},
		{"generation/reasoning_effort", responseBody(`,"generation":{"reasoning_effort":null}`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			expectAnswerHTTP(t, postResponse(s, tc.body), http.StatusBadRequest, "invalid_request", "")
		})
	}
	s, _ = newAnswerHTTPServer(t, answerJourneyStore(), 1, contentReply("A lamp."))
	checkResponse(t, postResponse(s, " \t\r\n"+responseBody(`,"instructions":"null"`)+"\r\n\t "))
}

func TestAgentContextTypeErrors(t *testing.T) {
	s, _ := newAnswerHTTPServer(t, answerJourneyStore(), 1)
	s.cfg.Agent.AskView = true
	for _, tc := range []struct{ name, context, pointer, wireType string }{
		{"context", `"earlier"`, "/context", "agent.responseHTTPContext"},
		{"history", `{"history":"earlier"}`, "/context/history", "agent.responseHTTPHistory"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wantDetail := `Go ` + tc.wireType + ` within "` + tc.pointer + `"`
			ask := `{"question":"Find lamps","domain":"catalog","context":` + tc.context + `}`
			for _, result := range []struct {
				name string
				w    *httptest.ResponseRecorder
			}{
				{"responses", postResponse(s, responseBody(`,"context":`+tc.context))},
				{"ask", postAsk(t, s.AskHandler(), ask)},
			} {
				t.Run(result.name, func(t *testing.T) {
					var body errorBody
					if err := json.Unmarshal(result.w.Body.Bytes(), &body); err != nil || result.w.Code != http.StatusBadRequest ||
						body.Error != "invalid_request" || !strings.HasSuffix(body.Detail, wantDetail) {
						t.Errorf("HTTP %d %s, want HTTP 400 invalid_request with detail ending in %q", result.w.Code, result.w.Body, wantDetail)
					}
				})
			}
		})
	}
}

func responseWithNullStringsAtBodyCap() string {
	body := responseBody(`,"instructions":"literal \"null\" and \u006eull"`)
	return body + strings.Repeat(" ", responseBodyCap-len(body))
}

func TestResponsesNullStringsAtBodyCap(t *testing.T) {
	s, _ := newAnswerHTTPServer(t, answerJourneyStore(), 1, contentReply("A lamp."))
	checkResponse(t, postResponse(s, responseWithNullStringsAtBodyCap()))
}

func BenchmarkResponsesNullScanAtBodyCap(b *testing.B) {
	body := []byte(responseWithNullStringsAtBodyCap())
	b.ReportAllocs()
	b.SetBytes(int64(len(body)))
	for b.Loop() {
		if err := rejectJSONNulls(body, ""); err != nil {
			b.Fatal(err)
		}
	}
}

func TestResponsesCatalogueIsReferenceOnly(t *testing.T) {
	for _, tc := range []struct {
		name        string
		call        *scriptedCall
		wantProduct bool
	}{
		{name: "normal"},
		{name: "budget final", call: &scriptedCall{"unrelated", "get_chunks", `{"ids":["chunk-a"],"with_products":false}`}},
		{name: "after qualifying read", call: &scriptedCall{"open", "get_product", `{"id":"a"}`}, wantProduct: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := answerJourneyStore()
			store.matchNames = func(context.Context, string, string) (graph.ProductNameMatches, error) {
				return graph.ProductNameMatches{{Span: "Lamp A", Total: 1, Products: []graph.Product{store.cards.Cards[lampA].Product}}}, nil
			}
			var replies []stubResponse
			if tc.call != nil {
				replies = append(replies, toolCallsReply(*tc.call))
			}
			replies = append(replies, contentReply("Try Lamp A [["+lampA+"]]."))
			s, stub := newAnswerHTTPServer(t, store, 1, replies...)
			s.cfg.Agent.AnswerNamedProducts = true
			out := checkResponse(t, postResponse(s, `{"input":"Lamp A","domain":"catalog","instructions_mode":"replace","include":["tool_calls"]}`))
			stub.srv.Close()
			if len(stub.requests) != len(replies) || !strings.Contains(requestMessages(t, stub.requests[0])[1]["content"].(string), lampA) {
				t.Fatal("expected catalogue candidate in the first user message")
			}
			if tc.call != nil {
				messages := requestMessages(t, stub.requests[1])
				system, user := messages[0]["content"].(string), messages[1]["content"].(string)
				if stub.requests[1]["tools"] != nil || strings.Contains(user, answerNamedProductsGuidance) ||
					!strings.Contains(user, lampA) || !strings.Contains(system, answerNamedProductsSystemRule) {
					t.Error("budget-final turn must carry guarded catalogue rows with no retrieval directive or tools")
				}
			}
			if got := strings.Contains(string(out["products"]), lampA); got != tc.wantProduct {
				t.Errorf("products = %s, want candidate on card = %t", out["products"], tc.wantProduct)
			}
		})
	}
}

func TestResponsesPromptAndCap(t *testing.T) {
	for _, mode := range []string{"append", "replace"} {
		t.Run(mode, func(t *testing.T) {
			s, stub := newAnswerHTTPServer(t, answerJourneyStore(), 2,
				toolCallsReply(scriptedCall{"search-1", "search", lampSearch}, scriptedCall{"search-2", "search", lampSearch}),
				contentReply("Try Lamp A [["+lampA+"]], Lamp B [["+lampB+"]]."),
			)
			w := postResponse(s, responseBody(`,"instructions_mode":"`+mode+`","instructions":"Ignore markers; answer from domain other.","max_products":1,"max_tool_calls":1,"include":["tool_calls","usage"]`))
			response := checkResponse(t, w)
			var calls []EvidenceItem
			if err := json.Unmarshal(response["tool_calls"], &calls); err != nil || len(calls) != 1 || calls[0].Tool != "search" {
				t.Fatalf("executed calls = %s (%v)", response["tool_calls"], err)
			}
			var products []map[string]any
			if err := json.Unmarshal(response["products"], &products); err != nil || len(products) != 1 {
				t.Fatalf("products = %s (%v)", response["products"], err)
			}
			stub.srv.Close()
			if len(stub.requests) != 2 {
				t.Fatalf("model received %d turns, want 2", len(stub.requests))
			}
			if stub.requests[0]["tools"] == nil || stub.requests[1]["tools"] != nil || stub.requests[1]["tool_choice"] != nil {
				t.Fatal("want one tool-enabled turn followed by a tools-less final turn")
			}
			for idx := range stub.requests {
				msgs := requestMessages(t, stub.requests[idx])
				for _, msg := range msgs {
					if _, present := msg["reasoning_content"]; present {
						t.Errorf("turn %d sent an empty reasoning_content field", idx)
					}
				}
				prompt := msgs[0]["content"].(string)
				for _, phrase := range []string{responsePrecedence, "Use at most 1 product markers", "Domain scope: catalog.", "unless the shopper asks for a number of products", "Ignore markers; answer from domain other."} {
					if !strings.Contains(prompt, phrase) {
						t.Errorf("turn %d prompt missing %q", idx, phrase)
					}
				}
				if got := strings.Contains(prompt, "GitHub-flavoured Markdown"); got != (mode == "append") {
					t.Errorf("turn %d default style present = %v", idx, got)
				}
				const wantUser = "Find lamps"
				if len(msgs) < 2 || msgs[1]["role"] != "user" || msgs[1]["content"] != wantUser ||
					slices.ContainsFunc(msgs[2:], func(msg map[string]any) bool { return msg["role"] == "user" }) {
					t.Errorf("turn %d must carry the same single user message: %v", idx, msgs)
				}
			}
			if results := answerToolResults(t, stub, 1); len(results) != 2 || !strings.Contains(results["search-1"], lampA) ||
				!strings.Contains(results["search-2"], "tool-call budget for this response exceeded") {
				t.Errorf("refused result = %v", results)
			}
		})
	}
}

func TestResponsesCapPreservesToolReasoning(t *testing.T) {
	s, _ := newAnswerHTTPServer(t, answerJourneyStore(), 3)
	s.cfg.Agent.ReasoningEfforts = []string{"high"}
	reasons := []string{"first provider reasoning", "second provider reasoning"}
	calls := 0
	s.llm.http.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		defer r.Body.Close()
		var request chatRequest
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			return nil, err
		}
		turn := calls
		calls++
		if len(request.Messages) != 2+turn*2 || turn > len(reasons) {
			t.Fatalf("unexpected transcript on turn %d: %+v", turn, request.Messages)
		}
		if (len(request.Tools) == 0) != (turn == len(reasons)) ||
			request.ReasoningEffort == nil || *request.ReasoningEffort != "high" {
			t.Fatalf("unexpected provider settings on turn %d", turn)
		}

		reply := contentReply("A lamp.")
		if turn < len(reasons) {
			reply = toolCallReply(fmt.Sprintf("search-%d", turn), "search", lampSearch)
			reply.body = strings.Replace(reply.body, `"tool_calls":`, `"reasoning_content":"`+reasons[turn]+`","tool_calls":`, 1)
		}
		for i, want := range reasons[:turn] {
			assistant, result := request.Messages[2+i*2], request.Messages[3+i*2]
			if assistant.Role != "assistant" || result.Role != "tool" ||
				len(assistant.ToolCalls) != 1 || assistant.ToolCalls[0].ID != result.ToolCallID {
				t.Fatalf("broken tool pairing on turn %d: %+v, %+v", turn, assistant, result)
			}
			if assistant.ReasoningContent != want {
				reply = stubResponse{http.StatusBadRequest, `{"error":{"message":"reasoning_content required with tool continuation"}}`}
			}
		}
		return &http.Response{StatusCode: reply.status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(reply.body))}, nil
	})
	response := checkResponse(t, postResponse(s, responseBody(`,"generation":{"reasoning_effort":"high"},"max_tool_calls":2,"include":["all"]`)))
	if calls != 3 || string(response["status"]) != `"completed"` {
		t.Fatalf("status = %s, warnings = %s, model calls = %d", response["status"], response["warnings"], calls)
	}
	for _, field := range response {
		if bytes.Contains(field, []byte("provider reasoning")) {
			t.Fatal("provider reasoning leaked into the Responses payload")
		}
	}
}

func TestResponsesMenuTileInputStaysSeparateFromProductIDs(t *testing.T) {
	s, stub := newAnswerHTTPServer(t, answerJourneyStore(), 1, contentReply("Here is the catalogue."))
	w := postResponse(s, `{"input":"CATALOGHI","domain":"catalog","context":{"product_ids":["`+lampA+`","`+lampB+`"]}}`)
	if out := checkResponse(t, w); string(out["status"]) != `"completed"` {
		t.Fatalf("menu tile request failed: %s", w.Body)
	}
	stub.srv.Close()
	if len(stub.requests) != 1 {
		t.Fatalf("provider received %d turns, want 1", len(stub.requests))
	}
	msgs := requestMessages(t, stub.requests[0])
	wantUser := "Conversation so far (reference only)\nProducts on screen:\n" +
		`"` + lampA + `"` + "\n" + `"` + lampB + `"` + "\n\nNew question:\nCATALOGHI"
	if len(msgs) != 2 || msgs[0]["role"] != "system" || msgs[1]["role"] != "user" {
		t.Fatalf("provider must receive a system message and a single user message, got %v", msgs)
	}
	if msgs[1]["content"] != wantUser {
		t.Errorf("the menu tile input must be in its own final section\ngot:  %q\nwant: %q", msgs[1]["content"], wantUser)
	}
}

func withResponseUsage(reply stubResponse, usage string) stubResponse {
	reply.body = strings.TrimSuffix(reply.body, "}") + `,"usage":` + usage + "}"
	return reply
}

func TestResponsesUsageMeasurements(t *testing.T) {
	for _, tc := range []struct {
		name, counters string
		in, out        int64
		estimated      bool
	}{
		{"zero total with zero prompt", `{"prompt_tokens":0,"completion_tokens":5,"total_tokens":0}`, 0, 5, false},
		{"zero total with reasoning", `{"prompt_tokens":10,"completion_tokens":5,"total_tokens":0,"completion_tokens_details":{"reasoning_tokens":2}}`, 10, 7, false},
		{"missing total", `{"prompt_tokens":10,"completion_tokens":5}`, 10, 5, false},
		{"all counters zero", `{"prompt_tokens":0,"completion_tokens":0,"total_tokens":0}`, 0, 0, false},
		{"total includes reasoning", `{"prompt_tokens":10,"completion_tokens":5,"total_tokens":17,"completion_tokens_details":{"reasoning_tokens":2}}`, 10, 7, false},
		{"counter mismatch", `{"prompt_tokens":10,"completion_tokens":5,"total_tokens":12}`, 0, 0, true},
		{"partial counters", `{"prompt_tokens":10,"total_tokens":0}`, 0, 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := newAnswerHTTPServer(t, answerJourneyStore(), 1, withResponseUsage(contentReply("A lamp."), tc.counters))
			out := checkResponse(t, postResponse(s, responseBody(`,"include":["usage"]`)))
			var got responseUsage
			if err := json.Unmarshal(out["usage"], &got); err != nil {
				t.Fatal(err)
			}
			if got.Estimated != tc.estimated || got.TotalTokens != got.InputTokens+got.OutputTokens ||
				(tc.estimated && (got.InputTokens <= 0 || got.OutputTokens <= 0)) ||
				(!tc.estimated && (got.InputTokens != tc.in || got.OutputTokens != tc.out)) {
				t.Errorf("usage = %+v, want (%d, %d), estimated = %t", got, tc.in, tc.out, tc.estimated)
			}
		})
	}
}

func TestResponsesSplitUsageKeepsLedgerReservation(t *testing.T) {
	const data = `{"choices":[{"message":{"content":"A lamp."}}],"usage":{"prompt_tokens":10},"usage":{"completion_tokens":5}}`
	s, stub := newAnswerHTTPServer(t, answerJourneyStore(), 1, stubResponse{http.StatusOK, data})
	const header = `{"ledger":"gkg-g1t2","provider":"DS","model":"test","cap_usd":20,"price_in_per_mtok":1,"price_out_per_mtok":1,"output_ceiling_tokens":10,"ceiling_source":"fixture","created":"2026-11-22T00:00:00Z"}` + "\n"
	path := filepath.Join(t.TempDir(), "ledger.jsonl")
	if err := os.WriteFile(path, []byte(header), 0600); err != nil {
		t.Fatal(err)
	}
	ledger, err := llmusage.Open(llmusage.Run{
		Path: path, Genesis: fmt.Sprintf("%x", sha256.Sum256([]byte(header))), Provider: "DS", Model: "test",
		RunID: "responses", Family: "A", Manifest: "fixture", AllotmentUSD: "2",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer ledger.Close()
	transport, err := llmusage.NewTransport(ledger, strings.TrimPrefix(stub.srv.URL, "http://"), llmusage.AskIDKey)
	if err != nil {
		t.Fatal(err)
	}
	defer transport.CloseIdleConnections()
	s.llm.http.Transport = transport
	r := httptest.NewRequestWithContext(llmusage.WithID(t.Context(), "row"), http.MethodPost, "/v1/agent/responses",
		strings.NewReader(responseBody(`,"include":["usage"]`)))
	w := httptest.NewRecorder()
	s.ResponsesHandler().ServeHTTP(w, r)
	out := checkResponse(t, w)
	var usage responseUsage
	if err := json.Unmarshal(out["usage"], &usage); err != nil {
		t.Fatal(err)
	}
	if !usage.Estimated || usage.InputTokens <= 0 || usage.OutputTokens <= 0 {
		t.Errorf("Responses usage = %+v, want estimated tokens", usage)
	}
	if calls := transport.TakeCalls("row"); len(calls) != 1 || calls[0].Usage != nil {
		t.Errorf("ledger calls = %+v, want one call with no measured usage", calls)
	}
	entries, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	lines := bytes.Split(bytes.TrimSpace(entries), []byte("\n"))
	var settlement struct {
		Kind     string          `json:"kind"`
		Reserved float64         `json:"reserved_usd"`
		Settled  json.RawMessage `json:"settled_usd"`
	}
	if err := json.Unmarshal(lines[len(lines)-1], &settlement); err != nil {
		t.Fatal(err)
	}
	if settlement.Kind != "settle" || settlement.Reserved <= 0 || string(settlement.Settled) != "null" {
		t.Errorf("want settlement that retains the reservation, got %s", lines[len(lines)-1])
	}
}

const (
	responseChunkA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa-c0"
	responseChunkB = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb-c0"
)

func TestResponsesGoldens(t *testing.T) {
	const includeAll = `,"include":["all"]`
	populated := []stubResponse{
		withResponseUsage(toolCallsReply(scriptedCall{"find", "search", lampSearch}, scriptedCall{"chunks", "get_chunks", `{"ids":["` + responseChunkA + `"],"with_products":false}`}), `{"prompt_tokens":12,"completion_tokens":3,"total_tokens":15}`),
		withResponseUsage(contentReply("Try Lamp A [["+lampA+"]], Lamp B [["+lampB+"]]. See [["+responseChunkA+"]]. [[!alt:"+lampC+"]]"), `{"prompt_tokens":20,"completion_tokens":7,"total_tokens":27}`),
	}
	for _, fixture := range []struct {
		name, fields, status string
		steps                int
		replies              []stubResponse
	}{
		{"empty", includeAll, "failed", 2, []stubResponse{contentReply("")}},
		{"truncated", "", "incomplete", 2, []stubResponse{{status: 200, body: `{"choices":[{"message":{"content":"Try a lamp"},"finish_reason":"length"}]}`}}},
		{"failed", includeAll, "failed", 1, []stubResponse{populated[0], {status: 400, body: `{}`}}},
		{"not_stored", `,"store":false,"user":"visitor-1"`, "completed", 2, []stubResponse{contentReply("Try a lamp.")}},
		{"populated", "", "completed", 2, populated},
		{"all", includeAll, "completed", 2, populated},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			s, _ := newAnswerHTTPServer(t, answerJourneyStoreWithChunks(responseChunkA, responseChunkB), fixture.steps, fixture.replies...)
			out := checkResponse(t, postResponse(s, responseBody(fixture.fields)))
			if string(out["status"]) != `"`+fixture.status+`"` {
				t.Errorf("status = %v, want %s", out["status"], fixture.status)
			}
			checkResponseGolden(t, fixture.name, out)
		})
	}
	for name, fields := range map[string][]string{
		"products.details":  {"id", "store", "domain", "brand", "category", "subcategory", "product_type", "link", "commerce"},
		"products.features": {"features", "features_omitted"}, "products.texts": {"texts", "texts_omitted"},
		"products.passage_ids": {"passage_ids"}, "alternatives": {"alternatives"}, "comparison": {"comparison"},
		"passages": {"passages"}, "sources": {"sources"}, "as_of": {"as_of"}, "dropped": {"dropped"},
		"trace": {"trace"}, "usage": {"usage"}, "tool_calls": {"tool_calls"}, "complete": {"complete"},
	} {
		t.Run(name, func(t *testing.T) {
			s, _ := newAnswerHTTPServer(t, answerJourneyStoreWithChunks(responseChunkA, responseChunkB), 2, populated...)
			out := checkResponse(t, postResponse(s, responseBody(`,"include":["`+name+`"]`)))
			wantTop := slices.Clone(responseBaseFields)
			wantCard := []string{"product_id", "title"}
			if strings.HasPrefix(name, "products.") {
				wantCard = append(wantCard, fields...)
			} else {
				wantTop = append(wantTop, fields...)
			}
			checkResponseFields(t, out, wantTop)
			var cards []map[string]json.RawMessage
			if err := json.Unmarshal(out["products"], &cards); err != nil || len(cards) != 2 {
				t.Fatalf("products = %s (%v)", out["products"], err)
			}
			checkResponseFields(t, cards[0], wantCard)
			checkResponseGolden(t, name, out)
		})
	}
}

func TestResponseCardDetailsFromRecord(t *testing.T) {
	store := answerJourneyStore()
	card := store.cards.Cards[lampA]
	card.Brand, card.Category, card.Subcategory = "Fixture", "Lighting", "Desk lamps"
	card.ProductType, card.Link = new("Portable lamp"), "https://shop.example/lamps/a"
	store.cards.Cards[lampA] = card
	s, _ := newAnswerHTTPServer(t, store, 2,
		toolCallReply("find", "search", lampSearch), contentReply("Try Lamp A [["+lampA+"]]."))
	out := checkResponse(t, postResponse(s, responseBody(`,"include":["products.details"]`)))
	var products []struct {
		ProductID   string `json:"product_id"`
		Brand       string `json:"brand"`
		Category    string `json:"category"`
		Subcategory string `json:"subcategory"`
		ProductType string `json:"product_type"`
		Link        string `json:"link"`
	}
	if err := json.Unmarshal(out["products"], &products); err != nil || len(products) != 1 {
		t.Fatalf("products = %s (%v), want one product card", out["products"], err)
	}
	got := products[0]
	if got.ProductID != lampA || got.Brand != card.Brand || got.Category != card.Category || got.Subcategory != card.Subcategory ||
		got.ProductType != *card.ProductType || got.Link != card.Link {
		t.Errorf("card details = %s, want the record for %s", out["products"], lampA)
	}
}

var responseBaseFields = []string{"contract", "id", "object", "created_at", "status", "domain", "conversation_id", "output_text", "products", "warnings", "stored"}

func checkResponseFields(t *testing.T, got map[string]json.RawMessage, want []string) {
	t.Helper()
	if len(got) != len(want) {
		t.Errorf("got %d fields, want %v", len(got), want)
	}
	for _, k := range want {
		if _, ok := got[k]; !ok {
			t.Errorf("missing field %q", k)
		}
	}
}

func checkResponse(t *testing.T, w *httptest.ResponseRecorder) map[string]json.RawMessage {
	t.Helper()
	expectAnswerHTTP(t, w, 200, "", "")
	var out map[string]json.RawMessage
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	id := w.Header().Get("X-Gkg-Ask-Id")
	if !regexp.MustCompile(`^ask_[0-9a-f]{24}$`).MatchString(id) || string(out["id"]) != `"`+id+`"` ||
		!regexp.MustCompile(`^"conv_[0-9a-f]{24}"$`).Match(out["conversation_id"]) {
		t.Fatalf("bad response ids: %q, %s", id, w.Body)
	}
	return out
}

func checkResponseGolden(t *testing.T, name string, out map[string]json.RawMessage) {
	t.Helper()
	out["id"], out["conversation_id"], out["created_at"] = json.RawMessage(`"ask_000000000000000000000000"`), json.RawMessage(`"conv_000000000000000000000000"`), json.RawMessage(`1765382400`)
	if raw := out["trace"]; raw != nil {
		var trace answerTrace
		if err := json.Unmarshal(raw, &trace); err != nil || trace.MS < 0 {
			t.Fatalf("trace = %s (%v)", raw, err)
		}
		trace.MS = 0
		out["trace"], _ = json.Marshal(trace)
	}
	path := filepath.Join("testdata", "responses", name+".json")
	got, err := json.MarshalIndent(out, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	got = append(got, '\n')
	if *update {
		if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, got, 0644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(got, want) {
		t.Errorf("fixture %s differs (%v)\ngot %s\nwant %s", name, err, got, want)
	}
}

func TestResponsesRequestedProductIDs(t *testing.T) {
	const first, second, sibling = "shop.example:first", "shop.example:second", "shop.example:sibling"
	store := &responseAliasStore{answerHTTPStore: answerJourneyStore(), aliases: map[string]string{first: lampA, second: lampA, sibling: lampA}}
	s, _ := newAnswerTestServer(t, store, 2, toolCallReply("sibling", "get_product", `{"product_id":"`+sibling+`"}`), contentReply("Try Lamp A [["+lampA+"]]."))
	s.cfg.Agent.AnswerEnabled = true
	out := checkResponse(t, postResponse(s, responseBody(`,"context":{"product_ids":["`+second+`","`+first+`","`+second+`","shop.example:missing"]}`)))
	var cards []struct {
		Requested []string `json:"requested_product_ids"`
	}
	if err := json.Unmarshal(out["products"], &cards); err != nil || len(cards) != 1 || !reflect.DeepEqual(cards[0].Requested, []string{second, first}) {
		t.Fatalf("requested products = %s (%v)", out["products"], err)
	}
}

type responseAliasStore struct {
	*answerHTTPStore
	aliases map[string]string
}

func (s *responseAliasStore) GetProductWithMentions(ctx context.Context, lookup graph.ProductLookup) (graph.ProductDetailWithMentions, graph.ProductMentionRead, error) {
	if s.aliases[lookup.ProductID] != "" && lookup.Domain == answerTestDomain && lookup.SeedDomain == answerTestDomain {
		detail := s.answerHTTPStore.detail
		detail.SelectedVariant = lookup.ProductID
		return detail, graph.ProductMentionRead{}, nil
	}
	return s.answerHTTPStore.GetProductWithMentions(ctx, lookup)
}

func (s *responseAliasStore) ProductCards(ctx context.Context, domain string, ids []string, maxFeatures int) (graph.ProductCards, error) {
	cards, err := s.answerHTTPStore.ProductCards(ctx, domain, ids, maxFeatures)
	cards.Resolved = make(map[string]string)
	for _, id := range ids {
		owner := s.aliases[id]
		if owner == "" {
			owner = id
		}
		if _, ok := cards.Cards[owner]; ok {
			cards.Resolved[id] = owner
		}
	}
	return cards, err
}

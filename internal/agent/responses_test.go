package agent

import (
	"bytes"
	"context"
	"encoding/json"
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
	w := postResponse(s, responseBody(`,"instructions":"`+strings.Repeat("a", responseBodyCap)+`"`))
	expectAnswerHTTP(t, w, http.StatusRequestEntityTooLarge, "body_too_large", "")
}

func TestResponsesPromptAndCap(t *testing.T) {
	for _, mode := range []string{"append", "replace"} {
		t.Run(mode, func(t *testing.T) {
			s, stub := newAnswerHTTPServer(t, answerJourneyStore(), 2,
				toolCallReply("search-1", "search", lampSearch),
				toolCallReply("search-2", "search", lampSearch),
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
			if len(stub.requests) != 3 {
				t.Fatalf("provider received %d turns, want 2 tool turns and 1 budget-final turn", len(stub.requests))
			}
			for _, idx := range []int{0, 2} {
				msgs := requestMessages(t, stub.requests[idx])
				prompt := msgs[0]["content"].(string)
				for _, phrase := range []string{responsePrecedence, "Use at most 1 product markers.", "within the request's domain scope", wantResponseQuestionRule, "Ignore markers; answer from domain other."} {
					if !strings.Contains(prompt, phrase) {
						t.Errorf("turn %d prompt missing %q", idx, phrase)
					}
				}
				if got := strings.Contains(prompt, "unless the shopper asks for a number of products"); got != (mode == "append") {
					t.Errorf("turn %d policy present = %v", idx, got)
				}
				const wantUser = "Conversation so far (reference only)\n\nNew question:\nFind lamps"
				if len(msgs) < 2 || msgs[1]["role"] != "user" || msgs[1]["content"] != wantUser ||
					slices.ContainsFunc(msgs[2:], func(msg map[string]any) bool { return msg["role"] == "user" }) {
					t.Errorf("turn %d must carry the same single framed user message: %v", idx, msgs)
				}
			}
			if results := answerToolResults(t, stub, 2); !strings.Contains(results["search-2"], "tool-call budget for this response exceeded") {
				t.Errorf("refused result = %v", results)
			}
		})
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

func TestResponsesGoldens(t *testing.T) {
	const includeAll = `,"include":["all"]`
	populated := []stubResponse{
		withResponseUsage(toolCallsReply(scriptedCall{"find", "search", lampSearch}, scriptedCall{"chunks", "get_chunks", `{"ids":["chunk-a"],"with_products":false}`}), `{"prompt_tokens":12,"completion_tokens":3,"total_tokens":15}`),
		withResponseUsage(contentReply("Try Lamp A [["+lampA+"]], Lamp B [["+lampB+"]]. See [[chunk-a]]. [[!alt:"+lampC+"]]"), `{"prompt_tokens":20,"completion_tokens":7,"total_tokens":27}`),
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
			s, _ := newAnswerHTTPServer(t, answerJourneyStore(), fixture.steps, fixture.replies...)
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
			s, _ := newAnswerHTTPServer(t, answerJourneyStore(), 2, populated...)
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

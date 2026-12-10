package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/alessiosavi/go-knowledge-graph/internal/api"
	"github.com/alessiosavi/go-knowledge-graph/internal/config"
	"github.com/alessiosavi/go-knowledge-graph/internal/conversation"
	"github.com/alessiosavi/go-knowledge-graph/internal/obs"
)

func TestResponsesStateJourneysJ1J2(t *testing.T) {
	store := answerJourneyStore()
	s, stub := newAnswerHTTPServer(t, store, 3,
		toolCallsReply(
			scriptedCall{"search", "search", lampSearch},
			scriptedCall{"chunks", "get_chunks", `{"ids":["chunk-b"],"with_products":false}`},
		),
		contentReply("Lamp A [["+lampA+"]] and Lamp B [["+lampB+"]]. See [[chunk-b]]."),
		contentReply("The second one [["+lampB+"]] weighs 180 g [[chunk-b]]."),
	)
	s.SetConversationStore(conversation.NewCache(conversation.NewMemory(conversation.MemoryOptions{}), 64, 1<<20))
	first := checkResponse(t, postResponse(s, responseBody(`,"include":["all"],"context":{"history":[{"role":"assistant","text":"Host-only preference: warm light"}]}`)))
	if first["stored"] != nil {
		t.Errorf("J1: stored must be omitted for a stored response, got %s", first["stored"])
	}
	second := checkResponse(t, postResponse(s, `{"input":"What does the second one weigh?","domain":"catalog","previous_response_id":`+string(first["id"])+`,"include":["passages","tool_calls"]}`))
	if string(second["previous_response_id"]) != string(first["id"]) ||
		string(second["conversation_id"]) != string(first["conversation_id"]) ||
		!strings.Contains(string(second["products"]), lampB) || !strings.Contains(string(second["passages"]), "chunk-b") ||
		string(second["tool_calls"]) != "[]" {
		t.Fatalf("J2: continuation lost its parent or evidence: %v", second)
	}
	stub.srv.Close()
	if len(stub.requests) != 3 {
		t.Fatalf("J2: got %d model requests, want 3", len(stub.requests))
	}
	prompt := requestMessages(t, stub.requests[2])[1]["content"].(string)
	if a, b := strings.Index(prompt, lampA), strings.Index(prompt, lampB); a < 0 || b <= a ||
		!strings.Contains(prompt, "Host-only preference: warm light") ||
		!strings.HasSuffix(prompt, "What does the second one weigh?") {
		t.Errorf("J2: missing product order or current question: %s", prompt)
	}
	var calls []EvidenceItem
	if err := json.Unmarshal(first["tool_calls"], &calls); err != nil || len(calls) != 2 {
		t.Errorf("J1: full response tool calls = %s (%v)", first["tool_calls"], err)
	}
}

const responseTestPath = "/v1/agent/responses"

func responseStateHTTP(s *Server) http.Handler {
	rest := api.NewServer(s.cfg, nil, nil)
	rest.Mount("POST "+responseTestPath, s.ResponsesHandler())
	rest.Mount("GET "+responseTestPath+"/{id}", s.GetResponseHandler())
	rest.Mount("DELETE "+responseTestPath+"/{id}", s.DeleteResponseHandler())
	rest.Mount("DELETE "+responseTestPath, s.DeleteResponseHandler())
	return rest.Handler()
}

func responseID(t *testing.T, data map[string]json.RawMessage) string {
	t.Helper()
	id, err := strconv.Unquote(string(data["id"]))
	if err != nil || len(id) != len("ask_")+24 || !strings.HasPrefix(id, "ask_") {
		t.Fatalf("invalid response ID %s (%v)", data["id"], err)
	}
	return id
}

func TestResponsesStateJourneyJ3(t *testing.T) {
	const variant = "shop.example:variant"
	store := &responseAliasStore{answerHTTPStore: answerJourneyStore(), aliases: map[string]string{variant: lampA}}
	s, _ := newAnswerTestServer(t, store, 2,
		toolCallReply("variant", "get_product", `{"product_id":"`+variant+`"}`),
		contentReply("Try Lamp A [["+lampA+"]]."),
		contentReply("Lamp A [["+lampA+"]]."),
	)
	s.cfg.Agent.AnswerEnabled = true
	s.SetConversationStore(conversation.NewMemory(conversation.MemoryOptions{}))
	h := responseStateHTTP(s)
	const include = `"include":["products.details","passages","comparison"]`
	w := doReq(t, h, http.MethodPost, responseTestPath, responseBody(`,"context":{"product_ids":["`+variant+`"]},`+include), nil)
	first := checkResponse(t, w)
	id := responseID(t, first)
	original := bytes.Clone(w.Body.Bytes())
	card := store.cards.Cards[lampA]
	card.Title = "Updated lamp title"
	store.cards.Cards[lampA] = card
	got := doReq(t, h, http.MethodGet, responseTestPath+"/"+id+"?include=products.details&include=passages&include=comparison", "", nil)
	expectAnswerHTTP(t, got, 200, "", "")
	if !bytes.Equal(got.Body.Bytes(), original) {
		t.Fatalf("POST/GET snapshots differ:\n%s\n%s", original, got.Body)
	}
	full := doReq(t, h, http.MethodGet, responseTestPath+"/"+id+"?include%5B%5D=all", "", nil)
	expectAnswerHTTP(t, full, 200, "", "")
	var more map[string]json.RawMessage
	if err := json.Unmarshal(full.Body.Bytes(), &more); err != nil || responseID(t, more) != id {
		t.Fatalf("GET all did not retrieve %s: %s (%v)", id, full.Body, err)
	}
	if string(more["comparison"]) != "null" || string(more["passages"]) != "[]" || more["usage"] == nil || !strings.Contains(string(more["tool_calls"]), variant) {
		t.Fatalf("GET all lost stored fields: %v", more)
	}
	next := checkResponse(t, postResponse(s, responseBody(`,"previous_response_id":"`+id+`"`)))
	for i, out := range []map[string]json.RawMessage{first, next} {
		var products []struct {
			Requested []string `json:"requested_product_ids"`
		}
		if err := json.Unmarshal(out["products"], &products); err != nil || len(products) != 1 || !reflect.DeepEqual(products[0].Requested, []string{variant}) {
			t.Fatalf("reply %d: requested products = %s (%v)", i, out["products"], err)
		}
	}
	if !strings.Contains(string(next["products"]), card.Title) {
		t.Fatalf("continuation did not use the current product: %s", next["products"])
	}
}

func TestResponsesStateJourneysJ4J5(t *testing.T) {
	logs := captureAskLogs(t)
	s, stub := newAnswerHTTPServer(t, answerJourneyStore(), 2,
		toolCallReply("search", "search", lampSearch),
		contentReply("Lamp A [["+lampA+"]]."),
	)
	s.cfg.Agent.Log = config.AgentLogFull
	memory := conversation.NewMemory(conversation.MemoryOptions{})
	s.SetConversationStore(memory)
	w := postResponse(s, responseBody(`,"instructions_mode":"replace","instructions":"Use one sentence."`))
	out := checkResponse(t, w)
	id := responseID(t, out)
	if id != w.Header().Get(obs.AgentAskIDHeader) || out["stored"] != nil || out["tool_calls"] != nil || out["usage"] != nil ||
		strings.Contains(string(out["products"]), "features") {
		t.Fatalf("wrong slim projection or response ID: %s", w.Body)
	}
	stub.srv.Close()
	system := requestMessages(t, stub.requests[0])[0]["content"].(string)
	if !strings.Contains(system, "Use one sentence.") || !strings.Contains(system, "These rules always apply") ||
		strings.Contains(system, responseAnswerPolicy(10)) {
		t.Fatalf("wrong replace prompt: %s", system)
	}
	ctx := t.Context()
	stored, err := memory.Get(ctx, responseAccess(ctx, answerTestDomain), id)
	if err != nil || stored.ID != id || stored.Instructions != "Use one sentence." || len(stored.InstructionsSHA256) != 64 ||
		stored.InstructionsMode != "replace" || stored.Turn.Output != "Lamp A." {
		t.Fatalf("unexpected stored record: %+v (%v)", stored, err)
	}
	kinds := map[string]bool{}
	for line := range bytes.SplitSeq(logs.Bytes(), []byte("\n")) {
		var entry struct {
			Message        string `json:"msg"`
			AskID          string `json:"ask_id"`
			ConversationID string `json:"conversation_id"`
			Caller         string `json:"caller"`
		}
		if json.Unmarshal(line, &entry) == nil && (entry.Message == "agent ask" || entry.Message == "agent tool call") {
			if entry.AskID != id || entry.ConversationID != stored.ConversationID || entry.Caller != "direct" {
				t.Fatalf("log does not correlate with the record: %s", line)
			}
			kinds[entry.Message] = true
		}
	}
	if len(kinds) != 2 {
		t.Fatalf("missing ask or tool logs: %s", logs.Bytes())
	}
}

func TestResponsesStateJourneyJ6(t *testing.T) {
	s, _ := newAnswerHTTPServer(t, answerJourneyStore(), 2, contentReply("First."), contentReply("Late branch."),
		contentReply("Lost reply."), contentReply("Late first response."), contentReply("Late unstored response."))
	h := responseStateHTTP(s)
	var during conversation.Operation
	var deletePath string
	memory := conversation.NewMemory(conversation.MemoryOptions{Before: func(_ context.Context, op conversation.Operation) error {
		if op == during {
			during = ""
			w := doReq(t, h, http.MethodDelete, deletePath, "", nil)
			if w.Code != http.StatusNoContent {
				return fmt.Errorf("in-flight deletion failed with %d: %s", w.Code, w.Body)
			}
		}
		return nil
	}})
	s.SetConversationStore(conversation.NewCache(memory, 64, 1<<20))
	first := checkResponse(t, doReq(t, h, http.MethodPost, responseTestPath, responseBody(""), nil))
	deletePath = responseTestPath + "/" + responseID(t, first)
	during = conversation.OpAppend
	branch := doReq(t, h, http.MethodPost, responseTestPath, responseBody(`,"previous_response_id":`+string(first["id"])), nil)
	expectAnswerHTTP(t, branch, 409, "conversation_deleted", "")
	expectAnswerHTTP(t, doReq(t, h, http.MethodGet, deletePath, "", nil), 404, "response_not_found", "")
	expectAnswerHTTP(t, doReq(t, h, http.MethodDelete, deletePath, "", nil), 204, "", "")

	lostID := responseID(t, checkResponse(t, doReq(t, h, http.MethodPost, responseTestPath, responseBody(`,"user":"visitor"`), nil)))
	during, deletePath = conversation.OpCreate, responseTestPath+"?user=visitor"
	late := doReq(t, h, http.MethodPost, responseTestPath, responseBody(`,"user":"visitor"`), nil)
	expectAnswerHTTP(t, late, 409, "conversation_deleted", "")
	expectAnswerHTTP(t, doReq(t, h, http.MethodGet, responseTestPath+"/"+lostID, "", nil), 404, "response_not_found", "")

	during = conversation.OpCheckWrite
	optedOut := doReq(t, h, http.MethodPost, responseTestPath, responseBody(`,"user":"visitor","store":false`), nil)
	expectAnswerHTTP(t, optedOut, 409, "conversation_deleted", "")
}

func TestResponsesStateJourneyJ7b(t *testing.T) {
	now := time.Now()
	s, _ := newAnswerHTTPServer(t, answerJourneyStore(), 2, contentReply("Expired."))
	s.SetConversationStore(conversation.NewCache(conversation.NewMemory(conversation.MemoryOptions{
		Retention: time.Minute, Now: func() time.Time { return now },
	}), 64, 1<<20))
	h := responseStateHTTP(s)
	id := responseID(t, checkResponse(t, postResponse(s, responseBody(""))))
	ctx := t.Context()
	if _, err := s.conversations.Replay(ctx, responseAccess(ctx, answerTestDomain), id); err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Minute)
	expectAnswerHTTP(t, doReq(t, h, http.MethodGet, responseTestPath+"/"+id, "", nil), 404, "response_not_found", "")
	expectAnswerHTTP(t, postResponse(s, responseBody(`,"previous_response_id":"`+id+`"`)), 404, "response_not_found", "")
}

func TestResponsesStateCallerAndScope(t *testing.T) {
	store := answerJourneyStore()
	store.subdomains = []string{"child"}
	s, _ := newAnswerHTTPServer(t, store, 2, contentReply("First."))
	s.cfg.Server.EdgeAssertionKey = "fixture-edge-assertion"
	s.SetConversationStore(conversation.NewMemory(conversation.MemoryOptions{}))
	h := responseStateHTTP(s)
	edge := map[string]string{"X-Gkg-Caller": "direct", "X-Gkg-Edge-Assertion": s.cfg.Server.EdgeAssertionKey}
	id := responseID(t, checkResponse(t, doReq(t, h, http.MethodPost, responseTestPath, responseBody(`,"user":"visitor"`), edge)))
	path := responseTestPath + "/" + id
	replay := responseBody(`,"previous_response_id":"` + id + `"`)
	missing := doReq(t, h, http.MethodGet, responseTestPath+"/ask_0123456789abcdef01234567", "", edge)
	expectAnswerHTTP(t, missing, 404, "response_not_found", "")
	for _, req := range []struct {
		method, path, body string
		headers            map[string]string
	}{
		{http.MethodGet, path, "", nil},
		{http.MethodDelete, path, "", nil},
		{http.MethodPost, responseTestPath, replay, nil},
		{http.MethodPost, responseTestPath, strings.Replace(replay, `"catalog"`, `"other"`, 1), edge},
	} {
		w := doReq(t, h, req.method, req.path, req.body, req.headers)
		if w.Code != 404 || w.Body.String() != missing.Body.String() || w.Header().Get(obs.AgentAskIDHeader) == "" {
			t.Errorf("%s %s: got %d %s, want identical not-found response", req.method, req.path, w.Code, w.Body)
		}
	}
	expectAnswerHTTP(t, doReq(t, h, http.MethodDelete, responseTestPath+"?user=visitor", "", nil), 204, "", "")
	expectAnswerHTTP(t, doReq(t, h, http.MethodGet, path, "", edge), 200, "", "")
	expectAnswerHTTP(t, doReq(t, h, http.MethodGet, path+"?domain=catalog", "", edge), 400, "invalid_request", "")
	expectAnswerHTTP(t, doReq(t, h, http.MethodDelete, path+"?domain=catalog", "", edge), 400, "invalid_request", "")
	expectAnswerHTTP(t, doReq(t, h, http.MethodDelete, responseTestPath+"?user=x&domain=catalog", "", edge), 400, "invalid_request", "")
	expectAnswerHTTP(t, doReq(t, h, http.MethodGet, path+"?include=invalid", "", edge), 400, "invalid_include", "")

	store.subdomains = nil
	expectAnswerHTTP(t, doReq(t, h, http.MethodGet, path, "", edge), 404, "response_not_found", "")
	expectAnswerHTTP(t, doReq(t, h, http.MethodPost, responseTestPath, replay, edge), 404, "response_not_found", "")
	expectAnswerHTTP(t, doReq(t, h, http.MethodDelete, path, "", edge), 204, "", "")
}

func TestResponsesStateStorageAdmission(t *testing.T) {
	s, _ := newAnswerHTTPServer(t, answerJourneyStore(), 2, contentReply("No store."), contentReply("Over capacity."))
	memory := conversation.NewMemory(conversation.MemoryOptions{MaxBytes: 1})
	s.SetConversationStore(memory)
	h := responseStateHTTP(s)
	for _, tc := range []struct{ fields, warnings string }{
		{`,"store":false`, `[]`},
		{`,"store":true`, `["not_stored"]`},
	} {
		out := checkResponse(t, postResponse(s, responseBody(tc.fields)))
		if string(out["stored"]) != "false" || string(out["warnings"]) != tc.warnings {
			t.Errorf("stored = %s, warnings = %s", out["stored"], out["warnings"])
		}
		expectAnswerHTTP(t, doReq(t, h, http.MethodGet, responseTestPath+"/"+responseID(t, out), "", nil), 404, "response_not_found", "")
	}
}

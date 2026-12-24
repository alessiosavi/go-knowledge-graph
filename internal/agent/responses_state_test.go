package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"
	"unicode/utf8"

	"github.com/alessiosavi/go-knowledge-graph/internal/api"
	"github.com/alessiosavi/go-knowledge-graph/internal/chunkread"
	"github.com/alessiosavi/go-knowledge-graph/internal/config"
	"github.com/alessiosavi/go-knowledge-graph/internal/conversation"
	"github.com/alessiosavi/go-knowledge-graph/internal/graph"
	"github.com/alessiosavi/go-knowledge-graph/internal/obs"
)

func TestWebUIStructuredResponse(t *testing.T) {
	// Matches the exact POST asserted by the answer settings UI journey.
	const body = `{"input":"Find lamps","domain":"catalog","store":false,"include":["all"],"instructions":"Use metric units.","instructions_mode":"replace","max_products":2,"max_tool_calls":3}`
	for _, backend := range []string{"memory", "sqlite"} {
		t.Run(backend, func(t *testing.T) {
			s, stub := newAnswerHTTPServer(t, answerJourneyStore(), 2, contentReply("A lamp."), contentReply("Still a lamp."))
			s.cfg.Agent.MaxToolCalls = 3
			var store conversation.ConversationStore = conversation.NewMemory(conversation.MemoryOptions{})
			if backend == "sqlite" {
				db, err := conversation.OpenSQLite(t.Context(), conversation.SQLiteOptions{Path: filepath.Join(t.TempDir(), "ui.db")})
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = db.Close() })
				store = db
			}
			s.SetConversationStore(store)
			for _, request := range []string{body, strings.Replace(body, "Find lamps", strings.Repeat("💡", 8000), 1)} {
				out := checkResponse(t, doReq(t, s.ResponsesHandler(), http.MethodPost, responseTestPath, request,
					map[string]string{"X-Gkg-Caller": "unattested-ui"}))
				if string(out["stored"]) != "false" || string(out["status"]) != `"completed"` {
					t.Fatalf("stateless response = %v", out)
				}
				if _, err := store.Replay(t.Context(), responseAccess(t.Context(), answerTestDomain), responseID(t, out)); !errors.Is(err, conversation.ErrNotFound) {
					t.Fatalf("stateless response replay error = %v, want not found", err)
				}
			}
			for _, invalid := range []string{
				strings.Replace(body, "Find lamps", strings.Repeat("💡", 8001), 1),
				strings.Replace(body, `"max_products":2`, `"max_products":null`, 1),
			} {
				expectAnswerHTTP(t, postResponse(s, invalid), http.StatusBadRequest, "invalid_request", "")
			}
			stub.srv.Close()
			if len(stub.requests) != 2 {
				t.Fatalf("model calls = %d, want 2", len(stub.requests))
			}
			prompt := requestMessages(t, stub.requests[0])[0]["content"].(string)
			if !strings.Contains(prompt, "Use metric units.") {
				t.Fatalf("system prompt must include the caller instructions, got %q", prompt)
			}
		})
	}
}

func TestResponsesStateJourneysJ1J2(t *testing.T) {
	store := answerJourneyStoreWithChunks(responseChunkA, responseChunkB)
	s, stub := newAnswerHTTPServer(t, store, 3,
		toolCallsReply(
			scriptedCall{"search", "search", lampSearch},
			scriptedCall{"chunks", "get_chunks", `{"ids":["` + responseChunkB + `"],"with_products":false}`},
		),
		contentReply("Lamp A [["+lampA+"]] and Lamp B [["+lampB+"]]. See [["+responseChunkB+"]]."),
		contentReply("The second one [["+lampB+"]] weighs 180 g [["+responseChunkB+"]]."),
	)
	s.SetConversationStore(conversation.NewCache(conversation.NewMemory(conversation.MemoryOptions{}), 64, 1<<20))
	first := checkResponse(t, postResponse(s, responseBody(`,"include":["all"],"context":{"history":[{"role":"assistant","text":"Host-only preference: warm light"}]}`)))
	if first["stored"] != nil {
		t.Errorf("J1: stored must be omitted for a stored response, got %s", first["stored"])
	}
	second := checkResponse(t, postResponse(s, `{"input":"What does the second one weigh?","domain":"catalog","previous_response_id":`+string(first["id"])+`,"include":["passages","tool_calls"]}`))
	if string(second["previous_response_id"]) != string(first["id"]) ||
		string(second["conversation_id"]) != string(first["conversation_id"]) ||
		!strings.Contains(string(second["products"]), lampB) || !strings.Contains(string(second["passages"]), responseChunkB) ||
		string(second["tool_calls"]) != "[]" {
		t.Fatalf("J2: continuation lost its parent or evidence: %v", second)
	}
	stub.srv.Close()
	if len(stub.requests) != 3 {
		t.Fatalf("J2: got %d model requests, want 3", len(stub.requests))
	}
	messages := requestMessages(t, stub.requests[2])
	if system := messages[0]["content"].(string); !strings.Contains(system, wantResponseConversationRule) {
		t.Errorf("J2: missing conversation rule in the stored continuation: %s", system)
	}
	prompt := messages[1]["content"].(string)
	if a, b := strings.Index(prompt, lampA), strings.Index(prompt, lampB); a < 0 || b <= a ||
		!strings.HasPrefix(prompt, "Conversation so far\n") ||
		!strings.Contains(prompt, "Host-only preference: warm light") ||
		!strings.HasSuffix(prompt, "What does the second one weigh?") {
		t.Errorf("J2: missing product order or current question: %s", prompt)
	}
	var calls []EvidenceItem
	if err := json.Unmarshal(first["tool_calls"], &calls); err != nil || len(calls) != 2 {
		t.Errorf("J1: full response tool calls = %s (%v)", first["tool_calls"], err)
	}
}

func TestResponseStoresOriginalQuestion(t *testing.T) {
	const question = " \u0301Night Light "
	s, stub := newAnswerHTTPServer(t, answerJourneyStore(), 1, contentReply("One lamp."))
	store := conversation.NewMemory(conversation.MemoryOptions{})
	s.SetConversationStore(store)
	out := checkResponse(t, postResponse(s, answerJSON(t, map[string]string{"input": question, "domain": answerTestDomain})))
	replay := requireCompactionReplay(t, store, responseID(t, out), 1)
	if got := replay.Turns[0].Input; got != question {
		t.Errorf("stored question = %q, want %q", got, question)
	}
	stub.srv.Close()
	if got := requestMessages(t, stub.requests[0])[1]["content"]; got != strings.TrimSpace(question) {
		t.Errorf("provider question = %q, want normalized text", got)
	}
}

func TestResponsePrefixRecoveryJourney(t *testing.T) {
	const output = "Lamps A and B fit. See the manuals."
	const modelText = "Lamps A and B[[shop.example:" + lampA + ", " + lampB + ", shop.example:unknown]] fit. " +
		"See the manuals [[chunk id: " + responseChunkA + "]] [[manual:" + responseChunkB + "]]."
	tools := toolCallsReply(
		scriptedCall{"search", "search", lampSearch},
		scriptedCall{"chunks", "get_chunks", `{"ids":["` + responseChunkA + `","` + responseChunkB + `"],"with_products":false}`},
	)
	reply := contentReply(modelText)
	s, _ := newAnswerHTTPServer(t, answerJourneyStoreWithChunks(responseChunkA, responseChunkB), 3, tools, reply, tools, reply)
	store := conversation.NewMemory(conversation.MemoryOptions{})
	s.SetConversationStore(store)

	w := postResponse(s, responseBody(`,"include":["all"]`))
	expectAnswerHTTP(t, w, http.StatusOK, "", "")
	var response struct {
		ID         string `json:"id"`
		Status     string `json:"status"`
		OutputText string `json:"output_text"`
		Products   []struct {
			ProductID string `json:"product_id"`
		} `json:"products"`
		Passages []answerPassage `json:"passages"`
		Dropped  *answerDropped  `json:"dropped"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if response.Status != "completed" || response.OutputText != output || response.Dropped == nil || *response.Dropped != (answerDropped{NotReturned: 1}) {
		t.Errorf("Responses status = %q, text = %q, dropped = %+v", response.Status, response.OutputText, response.Dropped)
	}
	if len(response.Products) != 2 || response.Products[0].ProductID != lampA || response.Products[1].ProductID != lampB {
		t.Errorf("Responses products = %+v, want cards for A and B in that order", response.Products)
	}
	if len(response.Passages) != 2 || response.Passages[0].ChunkID != responseChunkA || response.Passages[1].ChunkID != responseChunkB {
		t.Errorf("Responses passages = %+v, want manuals for A and B in that order", response.Passages)
	}
	turn := requireCompactionReplay(t, store, response.ID, 1).Turns[0]
	if turn.Output != output || !slices.Equal(turn.Evidence.CitedProducts, []string{lampA, lampB}) ||
		!slices.Equal(turn.Evidence.CitedPassages, []string{responseChunkA, responseChunkB}) {
		t.Errorf("stored turn = %q, cited products = %v, cited passages = %v", turn.Output, turn.Evidence.CitedProducts, turn.Evidence.CitedPassages)
	}
}

func TestResponsePastCitationIsNotReplayed(t *testing.T) {
	const output = "Course A is over. Course B is still ahead."
	s, stub := newAnswerTestServer(t, answerJourneyProductDetailsStore(), 3,
		toolCallsReply(scriptedCall{"read-a", "get_product", `{"id":"a"}`}, scriptedCall{"read-b", "get_product", `{"id":"b"}`}),
		contentReply("Course A[["+lampA+"]][[!past: "+lampA+"]] is over. Course B[["+lampB+"]] is still ahead."),
		contentReply("Course B is still ahead."),
	)
	s.cfg.Agent.AnswerEnabled = true
	store := conversation.NewMemory(conversation.MemoryOptions{})
	s.SetConversationStore(store)
	first := checkResponse(t, postResponse(s, responseBody(`,"max_products":1,"context":{"product_ids":["`+lampA+`"]},"include":["all"]`)))
	id := responseID(t, first)
	var cards []answerCardData
	if got := string(first["output_text"]); got != answerJSON(t, output) {
		t.Errorf("response text = %s, want %q", got, output)
	}
	if err := json.Unmarshal(first["products"], &cards); err != nil || len(cards) != 1 || cards[0].ProductID != lampB {
		t.Errorf("products on screen = %s, want %s", first["products"], lampB)
	}
	turn := requireCompactionReplay(t, store, id, 1).Turns[0]
	if turn.Output != output || !slices.Equal(turn.Cards, []string{lampB}) || !slices.Equal(turn.Evidence.CitedProducts, []string{lampB}) ||
		len(turn.ContextProductIDs) != 0 || len(turn.Evidence.Products) != 1 || turn.Evidence.Products[0].ID != lampB {
		t.Errorf("stored turn = %+v, want only the upcoming product carried forward", turn)
	}
	checkResponse(t, postResponse(s, `{"input":"When is the course on screen?","domain":"catalog","previous_response_id":`+string(first["id"])+
		`,"context":{"product_ids":["`+lampB+`"]}}`))
	stub.srv.Close()
	if len(stub.requests) != 3 {
		t.Fatalf("got %d provider requests, want 3", len(stub.requests))
	}
	prompt := requestMessages(t, stub.requests[2])[1]["content"].(string)
	if strings.Contains(prompt, lampA) || !strings.Contains(prompt, "Products on screen:\n"+answerJSON(t, lampB)) {
		t.Errorf("follow-up includes the past product or misses the current card: %s", prompt)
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
		!strings.Contains(system, "mark every product you opened that fits the request") || !strings.Contains(system, "Use at most 10 product markers") ||
		strings.Contains(system, answerLanguageRule) || strings.Contains(system, promptStyleRule) {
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

type responseBodyBeforeRead struct {
	io.Reader
	beforeRead func()
}

func (b *responseBodyBeforeRead) Read(p []byte) (int, error) {
	if b.beforeRead != nil {
		beforeRead := b.beforeRead
		b.beforeRead = nil
		beforeRead()
	}
	return b.Reader.Read(p)
}

func TestResponsesStateForgetDuringBodyRead(t *testing.T) {
	for _, tc := range []struct {
		name  string
		flood bool
	}{
		{name: "keyed fence"},
		{name: "after no-match flood", flood: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := newAnswerHTTPServer(t, answerJourneyStore(), 2,
				contentReply("Earlier conversation."), contentReply("In flight."), contentReply("Started after forget."))
			memory := conversation.NewMemory(conversation.MemoryOptions{MaxRecords: 2})
			s.SetConversationStore(conversation.NewCache(memory, 64, 1<<20))
			h := responseStateHTTP(s)
			earlier := checkResponse(t, doReq(t, h, http.MethodPost, responseTestPath, responseBody(`,"user":"earlier"`), nil))
			earlierPath := responseTestPath + "/" + responseID(t, earlier)
			forget := func(user string) {
				t.Helper()
				expectAnswerHTTP(t, doReq(t, h, http.MethodDelete, responseTestPath+"?user="+user, "", nil), 204, "", "")
			}
			body := responseBody(`,"user":"first-visit"`)
			r := httptest.NewRequest(http.MethodPost, responseTestPath, &responseBodyBeforeRead{
				Reader: strings.NewReader(body),
				beforeRead: func() {
					if tc.flood {
						for i := range 12 {
							forget("unmatched-" + strconv.Itoa(i))
						}
					}
					forget("first-visit")
					forget("earlier")
				},
			})
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			expectAnswerHTTP(t, doReq(t, h, http.MethodGet, earlierPath, "", nil), 404, "response_not_found", "")
			latePath := responseTestPath + "/" + w.Header().Get(obs.AgentAskIDHeader)
			get := doReq(t, h, http.MethodGet, latePath, "", nil)
			if w.Code != http.StatusConflict || get.Code != http.StatusNotFound {
				t.Fatalf("forget during the body read returned 204, subsequent POST = %d and GET = %d, want 409 and 404", w.Code, get.Code)
			}
			expectAnswerHTTP(t, w, 409, "conversation_deleted", "")
			fresh := checkResponse(t, doReq(t, h, http.MethodPost, responseTestPath, body, nil))
			freshPath := responseTestPath + "/" + responseID(t, fresh)
			expectAnswerHTTP(t, doReq(t, h, http.MethodGet, freshPath, "", nil), 200, "", "")
		})
	}
}

func TestResponsesStateOptOutForgetsLeaveWriteCapacity(t *testing.T) {
	s, _ := newAnswerHTTPServer(t, answerJourneyStore(), 2,
		contentReply("Opted out."), contentReply("Opted out."), contentReply("First stored turn."))
	h := responseStateHTTP(s)
	var pendingForget string
	s.SetConversationStore(conversation.NewCache(conversation.NewMemory(conversation.MemoryOptions{
		MaxRecords: 1,
		Before: func(_ context.Context, op conversation.Operation) error {
			if op == conversation.OpCheckWrite && pendingForget != "" {
				key := pendingForget
				pendingForget = ""
				w := doReq(t, h, http.MethodDelete, responseTestPath+"?user="+key, "", nil)
				if w.Code != http.StatusNoContent {
					return fmt.Errorf("forget returned %d: %s", w.Code, w.Body)
				}
			}
			return nil
		},
	}), 4, 1<<20))

	for _, user := range []string{"opted-out-one", "opted-out-two"} {
		pendingForget = user
		w := doReq(t, h, http.MethodPost, responseTestPath, responseBody(`,"store":false,"user":"`+user+`"`), nil)
		expectAnswerHTTP(t, w, http.StatusConflict, "conversation_deleted", "")
	}
	w := doReq(t, h, http.MethodPost, responseTestPath, responseBody(`,"store":true,"user":"fresh"`), nil)
	created := checkResponse(t, w)
	id := responseID(t, created)
	read := doReq(t, h, http.MethodGet, responseTestPath+"/"+id, "", nil)
	if created["stored"] != nil || read.Code != http.StatusOK {
		t.Fatalf("no response was ever stored, but a fresh keyed POST returned stored=%s warnings=%s and GET returned %d", created["stored"], created["warnings"], read.Code)
	}
}

func TestResponsesStateStoresAfterNoMatchForgetFlood(t *testing.T) {
	s, _ := newAnswerHTTPServer(t, answerJourneyStore(), 2, contentReply("First stored turn."))
	window := responseCreateWindow(s.timeout)
	// Advance the store clock without running an HTTP request with an old start time.
	now := time.Now().Add(-window)
	s.SetConversationStore(conversation.NewMemory(conversation.MemoryOptions{
		MaxRecords: 1, CreateWindow: window, Now: func() time.Time { return now },
	}))
	h := responseStateHTTP(s)
	for i := range 12 {
		path := responseTestPath + "?user=unmatched-" + strconv.Itoa(i)
		expectAnswerHTTP(t, doReq(t, h, http.MethodDelete, path, "", nil), http.StatusNoContent, "", "")
	}
	now = time.Now()
	created := checkResponse(t, doReq(t, h, http.MethodPost, responseTestPath,
		responseBody(`,"store":true,"user":"unmatched-11"`), nil))
	path := responseTestPath + "/" + responseID(t, created)
	expectAnswerHTTP(t, doReq(t, h, http.MethodGet, path, "", nil), http.StatusOK, "", "")
}

func TestResponsesStateForgetDeadlineIncludesBodyRead(t *testing.T) {
	s, stub := newAnswerHTTPServer(t, answerJourneyStore(), 2)
	s.timeout = time.Second
	synctest.Test(t, func(t *testing.T) {
		s.SetConversationStore(conversation.NewMemory(conversation.MemoryOptions{
			CreateWindow: responseCreateWindow(s.timeout),
		}))
		h := responseStateHTTP(s)
		r := httptest.NewRequest(http.MethodPost, responseTestPath, &responseBodyBeforeRead{
			Reader: strings.NewReader(responseBody(`,"user":"slow"`)),
			beforeRead: func() {
				expectAnswerHTTP(t, doReq(t, h, http.MethodDelete, responseTestPath+"?user=slow", "", nil), 204, "", "")
				time.Sleep(responseCreateWindow(s.timeout) + time.Second)
			},
		})
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		expectAnswerHTTP(t, w, 504, "agent_timeout", "")
	})
	stub.srv.Close()
	if len(stub.requests) != 0 {
		t.Fatal("expired request reached the answer backend")
	}
}

func TestResponsesStateUnkeyedCreateDeadlineIncludesBodyRead(t *testing.T) {
	store := answerJourneyStore()
	store.domains = func(context.Context, string) (bool, []string, error) {
		return false, nil, nil
	}
	s, _ := newAnswerHTTPServer(t, store, 2)
	s.timeout = time.Second
	synctest.Test(t, func(t *testing.T) {
		s.SetConversationStore(conversation.NewMemory(conversation.MemoryOptions{
			CreateWindow: responseCreateWindow(s.timeout),
		}))
		r := httptest.NewRequest(http.MethodPost, responseTestPath, &responseBodyBeforeRead{
			Reader: strings.NewReader(responseBody("")),
			beforeRead: func() {
				time.Sleep(responseCreateWindow(s.timeout) + time.Second)
			},
		})
		w := httptest.NewRecorder()
		responseStateHTTP(s).ServeHTTP(w, r)
		expectAnswerHTTP(t, w, 504, "agent_timeout", "")
	})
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

func TestReviewerForgetUserAdmissionAtFenceCapacity(t *testing.T) {
	now := time.Now()
	var beforeCreate func()
	memory := conversation.NewMemory(conversation.MemoryOptions{
		MaxRecords: 1, Now: func() time.Time { return now },
		Before: func(_ context.Context, op conversation.Operation) error {
			if op == conversation.OpCreate && beforeCreate != nil {
				beforeCreate()
			}
			return nil
		},
	})
	s, _ := newAnswerHTTPServer(t, answerJourneyStore(), 2, contentReply("First."), contentReply("In flight."))
	s.SetConversationStore(memory)
	h := responseStateHTTP(s)
	created := doReq(t, h, http.MethodPost, responseTestPath, responseBody(`,"user":"visitor"`), nil)
	id := responseID(t, checkResponse(t, created))
	for _, user := range []string{"unmatched", "another-unmatched", "third-unmatched"} {
		expectAnswerHTTP(t, doReq(t, h, http.MethodDelete, responseTestPath+"?user="+user, "", nil), 204, "", "")
	}
	beforeCreate = func() {
		now = time.Now()
		// The sole record slot is full. Forget must cover both the
		// stored conversation and the pending create.
		for _, user := range []string{"visitor", "in-flight"} {
			expectAnswerHTTP(t, doReq(t, h, http.MethodDelete, responseTestPath+"?user="+user, "", nil), 204, "", "")
		}
	}
	late := doReq(t, h, http.MethodPost, responseTestPath, responseBody(`,"user":"in-flight"`), nil)
	expectAnswerHTTP(t, late, 409, "conversation_deleted", "")
	expectAnswerHTTP(t, doReq(t, h, http.MethodGet, responseTestPath+"/"+id, "", nil), 404, "response_not_found", "")
	expectAnswerHTTP(t, doReq(t, h, http.MethodDelete, responseTestPath+"/"+id, "", nil), 204, "", "")
}

func TestReviewerReadOnlyContinuationRenewsIdleRetention(t *testing.T) {
	for _, tc := range []struct {
		name, store, warnings string
	}{
		{"opted out", "false", "[]"},
		{"at capacity", "true", `["not_stored"]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Now()
			memory := conversation.NewMemory(conversation.MemoryOptions{
				MaxRecords: 1, Retention: time.Hour, Now: func() time.Time { return now },
			})
			s, _ := newAnswerHTTPServer(t, answerJourneyStore(), 2, contentReply("First."), contentReply("Followed up."))
			s.SetConversationStore(conversation.NewCache(memory, 64, 1<<20))
			h := responseStateHTTP(s)
			first := checkResponse(t, postResponse(s, responseBody("")))
			parent := responseID(t, first)
			now = now.Add(45 * time.Minute)
			next := checkResponse(t, postResponse(s, responseBody(`,"previous_response_id":"`+parent+`","store":`+tc.store)))
			if string(next["previous_response_id"]) != string(first["id"]) || string(next["stored"]) != "false" ||
				string(next["warnings"]) != tc.warnings {
				t.Fatalf("did not continue without storing: %v", next)
			}
			now = now.Add(16 * time.Minute)
			expectAnswerHTTP(t, doReq(t, h, http.MethodGet, responseTestPath+"/"+parent, "", nil), 200, "", "")
		})
	}
}

func TestReviewerReplayErrorDoesNotLogPriorShopperText(t *testing.T) {
	logs := captureAskLogs(t)
	const private = "private shopper mailbox test marker"
	s, stub := newAnswerHTTPServer(t, answerJourneyStore(), 2,
		contentReply("First."),
		stubResponse{status: http.StatusBadRequest, body: `{"error":{"message":"provider preview: ` + private + `"}}`},
	)
	s.cfg.Agent.Log = config.AgentLogOff
	s.SetConversationStore(conversation.NewMemory(conversation.MemoryOptions{}))
	first := checkResponse(t, postResponse(s, `{"input":"`+private+`","domain":"catalog"}`))
	id := responseID(t, first)
	failure := postResponse(s, responseBody(`,"previous_response_id":"`+id+`"`))
	expectAnswerHTTP(t, failure, 502, "", "")
	stub.srv.Close()
	if len(stub.requestBodies) != 2 || !strings.Contains(string(stub.requestBodies[1]), private) {
		t.Fatalf("provider stub did not receive the historical marker")
	}
	if strings.Contains(logs.String(), private) {
		t.Fatal("provider-error warning logged the prior shopper text with agent logging off")
	}
	if !strings.Contains(logs.String(), `"ask_id":"`+failure.Header().Get(obs.AgentAskIDHeader)+`"`) ||
		!strings.Contains(logs.String(), `"error_class":"agent_error"`) ||
		!strings.Contains(logs.String(), `"upstream_status":400`) {
		t.Fatal("provider-error warning omitted the ask ID, error class or upstream status")
	}
}

func TestResponseReplayBudgetFinalFailureLogging(t *testing.T) {
	const private = "private historical shopper marker"
	for _, mode := range []string{config.AgentLogOff, config.AgentLogCalls, config.AgentLogFull} {
		t.Run(mode, func(t *testing.T) {
			logs := captureAskLogs(t)
			s, stub := newAnswerHTTPServer(t, answerJourneyStore(), 1, contentReply("First."),
				toolCallReply("chunks", "get_chunks", `{"ids":["chunk-a"],"with_products":false}`),
				stubResponse{status: http.StatusBadRequest, body: `{"error":{"message":"provider preview: ` + private + ` sekret-key"}}`},
			)
			s.cfg.Agent.Log = mode
			s.SetConversationStore(conversation.NewMemory(conversation.MemoryOptions{}))
			first := checkResponse(t, postResponse(s, `{"input":"`+private+`","domain":"catalog"}`))
			response := postResponse(s, responseBody(`,"previous_response_id":`+string(first["id"])))
			out := checkResponse(t, response)
			if !strings.Contains(string(out["warnings"]), "final_turn_failed") {
				t.Fatalf("did not reach the budget-final fallback: %s", response.Body)
			}
			stub.srv.Close()
			if len(stub.requestBodies) != 3 || !strings.Contains(string(stub.requestBodies[2]), private) {
				t.Fatal("budget-final turn did not receive the historical marker")
			}
			for line := range strings.SplitSeq(logs.String(), "\n") {
				if !strings.Contains(line, "agent: budget final turn failed") {
					continue
				}
				if strings.Contains(line, "sekret-key") || strings.Contains(line, private) != (mode != config.AgentLogOff) {
					t.Fatal("budget-final warning did not respect log mode or credential redaction")
				}
				if mode == config.AgentLogOff && (!strings.Contains(line, `"upstream_status":400`) ||
					!strings.Contains(line, response.Header().Get(obs.AgentAskIDHeader))) {
					t.Fatal("budget-final warning omitted upstream status or ask ID")
				}
				return
			}
			t.Fatal("missing budget-final warning")
		})
	}
}

func TestResponsesStateRequiresCallerAttestation(t *testing.T) {
	s, _ := newAnswerHTTPServer(t, answerJourneyStore(), 2,
		contentReply("Operator."), contentReply("Attested."), contentReply("Stateless."))
	s.cfg.Server.APIKey = "fixture-backend-bearer"
	s.cfg.Server.EdgeAssertionKey = "fixture-edge-assertion"
	s.SetConversationStore(conversation.NewMemory(conversation.MemoryOptions{}))
	h := responseStateHTTP(s)
	const bearer = "Bearer fixture-backend-bearer"
	direct := map[string]string{"Authorization": bearer}
	attested := map[string]string{
		"Authorization": bearer, "X-Gkg-Caller": "alice", "X-Gkg-Edge-Assertion": s.cfg.Server.EdgeAssertionKey,
	}
	directID := responseID(t, checkResponse(t, doReq(t, h, http.MethodPost, responseTestPath, responseBody(`,"user":"visitor"`), direct)))
	edgeID := responseID(t, checkResponse(t, doReq(t, h, http.MethodPost, responseTestPath, responseBody(""), attested)))
	expectAnswerHTTP(t, doReq(t, h, http.MethodGet, responseTestPath+"/"+edgeID, "", attested), 200, "", "")

	for _, tc := range []struct {
		name, method, path, body string
	}{
		{"store", http.MethodPost, responseTestPath, responseBody(`,"store":true`)},
		{"default store", http.MethodPost, responseTestPath, responseBody("")},
		{"replay without store", http.MethodPost, responseTestPath, responseBody(`,"store":false,"previous_response_id":"` + directID + `"`)},
		{"get", http.MethodGet, responseTestPath + "/" + directID, ""},
		{"delete id", http.MethodDelete, responseTestPath + "/" + directID, ""},
		{"delete user", http.MethodDelete, responseTestPath + "?user=visitor", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, assertion := range []string{"", "wrong-assertion"} {
				headers := map[string]string{"Authorization": bearer, "X-Gkg-Caller": "alice"}
				if assertion != "" {
					headers["X-Gkg-Edge-Assertion"] = assertion
				}
				expectAnswerHTTP(t, doReq(t, h, tc.method, tc.path, tc.body, headers), 403, "caller_unattested", "")
			}
		})
	}
	expectAnswerHTTP(t, doReq(t, h, http.MethodPost, responseTestPath, responseBody(`,"store":false,"user":"visitor"`),
		map[string]string{"Authorization": bearer, "X-Gkg-Caller": "alice"}), 200, "", "")
	expectAnswerHTTP(t, doReq(t, h, http.MethodGet, responseTestPath+"/"+directID, "", direct), 200, "", "")
	expectAnswerHTTP(t, doReq(t, h, http.MethodDelete, responseTestPath+"?user=visitor", "", direct), 204, "", "")
}

type replayPassageStore struct {
	*answerHTTPStore
	textReads, pointReads int
}

func (s *replayPassageStore) ChunkNeighbourhood(ctx context.Context, id string, n int) (graph.Chunk, []graph.Chunk, error) {
	s.pointReads++
	return s.answerHTTPStore.ChunkNeighbourhood(ctx, id, n)
}

func (s *replayPassageStore) ChunkExcerpts(_ context.Context, scope graph.Scope, ids []string, maxBytes int) (map[string]graph.Chunk, error) {
	s.textReads++
	if scope.Root != answerTestDomain || maxBytes != chunkread.ChunkTextCap {
		return nil, fmt.Errorf("unexpected excerpt scope %v or cap %d", scope, maxBytes)
	}
	out := make(map[string]graph.Chunk)
	for _, id := range ids {
		c, err := s.readChunk(id)
		if err != nil {
			return nil, err
		}
		out[id] = c
	}
	return out, nil
}

// A graph read that fails while rehydrating a continuation is a hydration
// error like every other graph read on the route, without internal text.
func TestResponsesStateRehydrationReadError502(t *testing.T) {
	store := answerJourneyStore()
	s, _ := newAnswerHTTPServer(t, store, 2,
		toolCallsReply(scriptedCall{"search", "search", lampSearch}),
		contentReply("Lamp A [["+lampA+"]]."),
	)
	s.SetConversationStore(conversation.NewCache(conversation.NewMemory(conversation.MemoryOptions{}), 64, 1<<20))
	first := checkResponse(t, postResponse(s, responseBody(``)))
	store.readCards = func(context.Context) error { return errors.New("fixture graph read failed") }
	w := postResponse(s, `{"input":"And the price?","domain":"catalog","previous_response_id":`+string(first["id"])+`}`)
	expectAnswerHTTP(t, w, http.StatusBadGateway, "hydration_error", "")
	if strings.Contains(w.Body.String(), "fixture graph read failed") {
		t.Error("internal error text leaked into the response")
	}
}

func TestResponseReplayBatchesPassageReads(t *testing.T) {
	store := &replayPassageStore{answerHTTPStore: answerJourneyStore()}
	store.docs = make(map[string]graph.ChunkDocument)
	const textPrefix = "a"
	longText := textPrefix + strings.Repeat("é", chunkread.ChunkTextCap)
	store.readChunk = func(id string) (graph.Chunk, error) {
		docID, domain := store.docs[id].DocumentID, answerTestDomain
		switch id {
		case "c-96":
			docID = "reassigned-after-document-read"
		case "c-97":
			domain = "out-of-scope"
		}
		return graph.Chunk{ID: id, Domain: domain, DocID: docID, Text: longText}, nil
	}
	var turns []conversation.Turn
	for i := range 10 {
		var evidence conversation.Evidence
		for j := range 10 {
			n := i*10 + j
			id, docID := fmt.Sprintf("c-%d", n), fmt.Sprintf("d-%d", n)
			if n != 99 {
				store.docs[id] = graph.ChunkDocument{DocumentID: docID, Title: docID, Domain: answerTestDomain}
			}
			if n == 98 {
				docID = "reassigned-since-citation"
			}
			evidence.Passages = append(evidence.Passages, conversation.PassageRef{ID: id, DocumentID: docID})
			evidence.CitedPassages = append(evidence.CitedPassages, id)
		}
		turns = append(turns, conversation.Turn{Evidence: evidence})
	}
	s := &Server{store: store}
	ctx := withScope(t.Context(), graph.Exact(answerTestDomain))
	seen := newSeenIndex()
	ref := responsePromptReference{}
	c := &responseConversation{parent: &conversation.Replay{Turns: turns}}
	if err := s.rehydrateResponse(ctx, &answerLoopState{Seen: seen}, c, *c.parent, &ref); err != nil {
		t.Fatal(err)
	}
	if store.documentReads != 1 || store.textReads != 1 || store.pointReads != 0 {
		t.Fatalf("expected one document read and one excerpt batch, got %d document, %d batch and %d fixture reads",
			store.documentReads, store.textReads, store.pointReads)
	}
	if len(ref.passages) != 96 || ref.passages[0].chunkID != "c-0" || ref.passages[95].chunkID != "c-95" {
		t.Fatalf("unexpected replay passage set: %v", ref.passages)
	}
	for _, id := range []string{"c-96", "c-97", "c-98", "c-99"} {
		if len(seen.Excerpts(id)) != 0 {
			t.Errorf("rehydrated stale or out-of-scope passage %s", id)
		}
	}
	excerpts := seen.Excerpts("c-0")
	if len(excerpts) != 1 || !excerpts[0].Truncated ||
		len(excerpts[0].Text) != chunkread.ChunkTextCap-1 || !utf8.ValidString(excerpts[0].Text) {
		t.Fatalf("excerpt did not respect the UTF-8 byte limit")
	}
}

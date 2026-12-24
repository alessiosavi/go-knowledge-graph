package agent

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"testing/cryptotest"
	"time"

	"github.com/alessiosavi/go-knowledge-graph/internal/chunkread"
	"github.com/alessiosavi/go-knowledge-graph/internal/conversation"
	"github.com/alessiosavi/go-knowledge-graph/internal/graph"
	"github.com/alessiosavi/go-knowledge-graph/internal/vocabulary"
)

const (
	termJourneyPhrase  = "amber band"
	termJourneyDrive   = "high-speed drive"
	termJourneyGauge   = "small gauge"
	termJourneyNote    = "The band identifies the drive, separate from the motor."
	termJourneyChunkA  = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa-c0"
	termJourneyChunkB  = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb-c0"
	termJourneyUnknown = "cccccccccccccccccccccccccccccccc-c0"
)

func TestReviewerTermPassageOnlyVerified(t *testing.T) {
	s, _, sim, startup := newTermStepServer(t,
		toolCallReply("ordinary", "search", `{"kind":"chunk","query":"drive"}`),
		contentReply("See the manual [["+termJourneyChunkA+"]]."))
	s.SetVocabulary(startup)
	sim.chunks = []graph.ChunkSearchRow{{
		ID: termJourneyChunkA, DocID: sim.docs[termJourneyChunkA].DocumentID, Domain: answerTestDomain,
		Title: "Guide", Text: "Different excerpt from the ordinary search round.",
	}}
	out := checkResponse(t, termPost(s, t.Context(), map[string]any{"input": termJourneyPhrase + " drive", "store": false}))
	got := termResponsePassages(t, out)
	if len(got) != 1 || len(got[0].Excerpts) != 1 || got[0].Excerpts[0].Text != sim.passages[termJourneyChunkA] {
		t.Fatalf("want exactly the verified term excerpt, got %s", out["passages"])
	}
}

type termStepStore struct {
	*answerProductDetailsHTTPStore
	passages     map[string]string
	readPassage  func(context.Context) error
	passReads    int
	query        string
	hits         []graph.Product
	fullFeatures map[string][]string
}

func (s *termStepStore) Passage(ctx context.Context, scope Scope, id string) (vocabulary.Passage, error) {
	s.passReads++
	if s.readPassage != nil {
		return vocabulary.Passage{}, s.readPassage(ctx)
	}
	p, ok := s.passages[id]
	if !ok || scope != (Scope{Domain: answerTestDomain, Store: "shop.example"}) {
		return vocabulary.Passage{}, vocabulary.ErrPassageNotFound
	}
	doc := s.docs[id]
	return vocabulary.Passage{
		ID: id, DocumentID: doc.DocumentID, Text: []byte(p), SHA256: fmt.Sprintf("%x", sha256.Sum256([]byte(p))),
		DocumentTitle: doc.Title, Source: doc.Source, SourceKind: doc.SourceKind,
		DocumentDate: doc.DocumentDate, DocumentDateSource: doc.DocumentDateSource,
	}, nil
}

func (*termStepStore) RecordText(context.Context, Scope, string, string) (string, bool, error) {
	return "", false, nil
}

func (s *termStepStore) GetVocabularyProduct(ctx context.Context, scope Scope, id string) (graph.ProductDetail, error) {
	p, _, err := s.GetProductWithMentions(ctx, graph.ProductLookup{ID: id, Domain: scope.Domain, SeedDomain: scope.Domain, WithTexts: true})
	return p.ProductDetail, err
}

func (s *termStepStore) ProductCardsWithFeatureValues(ctx context.Context, domain string, ids []string, cap int) (graph.ProductCards, map[string][]string, error) {
	cards, err := s.ProductCards(ctx, domain, ids, cap)
	return cards, s.fullFeatures, err
}

func newTermStepServer(t *testing.T, replies ...stubResponse) (*Server, *llmStub, *termStepStore, VocabularyStartup) {
	t.Helper()
	stub := newLLMStub(t, replies...)
	s, sim, startup := newTermStepServerForEndpoint(t, stub.srv.URL)
	return s, stub, sim, startup
}

func newTermStepServerForEndpoint(t *testing.T, baseURL string) (*Server, *termStepStore, VocabularyStartup) {
	t.Helper()
	base := answerJourneyStoreWithChunks(termJourneyChunkA, termJourneyChunkB)
	base.cards.AsOf.Stores = []graph.StoreWatermark{{Store: "shop.example"}}
	sim := &termStepStore{
		answerProductDetailsHTTPStore: &answerProductDetailsHTTPStore{answerHTTPStore: base, details: make(map[string]graph.ProductDetail)},
		passages:                      map[string]string{termJourneyChunkA: "  Drive setup with a 7:3 gear and <brackets>.\n", termJourneyChunkB: "Gauge setup with a 4 mm stem."},
		fullFeatures:                  make(map[string][]string),
	}
	for i, id := range []string{lampA, lampB, lampC, "shop.example:d", "shop.example:e"} {
		card := answerCard(id, string(rune('a'+i)), answerEvidence("finish", "satin"))
		card.Category, card.Title = "drive assembly", "Bench drive"
		card.Features[0].Feature.Kind = "enum"
		card.Features[0].Feature.Cardinality = "single"
		if i == 2 {
			card.Category, card.Title = "motor", "Bench motor"
		}
		sim.cards.Cards[id] = card
		sim.fullFeatures[id] = append(make([]string, 45), "7:3")
		detail := graph.ProductDetail{
			Product: card.Product, Features: append(slices.Clone(card.Features), answerEvidence("gear", "7:3")),
			ProductTextFields: &graph.ProductTextFields{
				Texts: []graph.ProductText{{Key: "finish", Text: "Factory satin finish.", Checked: true}},
			},
		}
		sim.details[card.ID] = detail
		if i < 3 || i == 4 {
			sim.hits = append(sim.hits, card.Product)
		}
	}
	// The production tool result contains a fitted record. The clocked
	// projection test supplies full hydration values separately.
	base.detail = graph.ProductDetailWithMentions{ProductDetail: sim.details["d"]}
	base.productSearchToolStore.products = func(_ context.Context, query, domain string, _ int) ([]graph.Product, error) {
		sim.query = query
		if domain != answerTestDomain {
			return nil, fmt.Errorf("unexpected scope %q", domain)
		}
		return sim.hits, nil
	}
	cfg := enabledCfg(baseURL)
	cfg.Agent.AnswerEnabled, cfg.Agent.MaxSteps = true, 1
	s := NewServer(cfg, nil, nil)
	s.store, s.llm.backoff = sim, nil
	v := vocabulary.Vocabulary{Domain: answerTestDomain, Version: 2, Locale: "en", Terms: []vocabulary.Term{{
		ID: "amber-band", Phrases: []string{termJourneyPhrase},
		Readings: []vocabulary.Reading{
			{ID: "drive", Label: termJourneyDrive, PickPhrases: []string{"drive"}, OtherTypePhrases: []string{"motor"},
				OtherTypeNote: termJourneyNote, ProductQuery: "geared drive", ProductTypeAny: []string{"drive"}, RequireAny: []string{"7:3"}},
			{ID: "gauge", Label: termJourneyGauge, PickPhrases: []string{"gauge"}, ProductQuery: "stem gauge",
				ProductTypeAny: []string{"gauge"}, RequireAny: []string{"4"}},
		},
	}}}
	for i, id := range []string{termJourneyChunkA, termJourneyChunkB} {
		v.Terms[0].Readings[i].Passages = []vocabulary.PassageRef{{ID: id, SHA256: fmt.Sprintf("%x", sha256.Sum256([]byte(sim.passages[id])))}}
	}
	active, status := vocabulary.Prepare(t.Context(), v, "synthetic", sim, sim)
	if status.State != "on" || len(active.Terms) != 1 {
		t.Fatalf("fixture vocabulary not active: %+v", status)
	}
	sim.passReads = 0
	return s, sim, VocabularyStartup{active: map[string]vocabulary.Active{answerTestDomain: active}}
}

func termPost(s *Server, ctx context.Context, fields map[string]any) *httptest.ResponseRecorder {
	fields["domain"] = answerTestDomain
	if _, ok := fields["include"]; !ok {
		fields["include"] = []string{"all"}
	}
	body, err := json.Marshal(fields)
	if err != nil {
		panic(err)
	}
	r := httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/agent/responses", bytes.NewReader(body))
	w := httptest.NewRecorder()
	s.ResponsesHandler().ServeHTTP(w, r)
	return w
}

func termWireBody(t *testing.T, raw []byte) map[string]any {
	t.Helper()
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err != nil {
		t.Fatal(err)
	}
	return obj
}

func TestTermNoneWireParity(t *testing.T) {
	for _, mode := range []string{"append", "replace"} {
		t.Run(mode, func(t *testing.T) {
			run := func(active bool) [][]byte {
				s, stub, sim, startup := newTermStepServer(t, toolCallReply("ordinary", "search", lampSearch), contentReply("A lamp."))
				if active {
					s.SetVocabulary(startup)
				}
				cryptotest.SetGlobalRandom(t, 41)
				w := termPost(s, t.Context(), map[string]any{"input": "Show protective sleeves", "store": false,
					"instructions_mode": mode, "instructions": "Use short sentences.",
					"context": AnswerContext{History: []HistoryTurn{{Role: "user", Text: termJourneyPhrase}}}})
				checkResponse(t, w)
				stub.srv.Close()
				if len(stub.requestBodies) != 2 || sim.passReads != 0 {
					t.Fatalf("provider calls=%d, passage reads=%d", len(stub.requestBodies), sim.passReads)
				}
				return stub.requestBodies
			}
			if without, with := run(false), run(true); !slices.EqualFunc(without, with, bytes.Equal) {
				t.Fatal("NONE altered initial or final provider bytes")
			}
		})
	}
}

func TestTermLegacyWireAndReplyParity(t *testing.T) {
	for _, route := range []string{"answer", "ask"} {
		t.Run(route, func(t *testing.T) {
			run := func(active bool) ([][]byte, []byte) {
				s, stub, sim, startup := newTermStepServer(t, toolCallReply("ordinary", "search", lampSearch), contentReply("Ordinary answer."))
				if active {
					s.SetVocabulary(startup)
				}
				body := `{"question":"` + termJourneyPhrase + `","domain":"catalog"}`
				var w *httptest.ResponseRecorder
				if route == "answer" {
					w = postAnswer(t, s, body)
				} else {
					w = postAsk(t, s.AskHandler(), body)
				}
				expectAnswerHTTP(t, w, http.StatusOK, "", "")
				stub.srv.Close()
				if sim.passReads != 0 || len(stub.requestBodies) != 2 {
					t.Fatalf("passage reads=%d provider calls=%d", sim.passReads, len(stub.requestBodies))
				}
				var fields map[string]json.RawMessage
				if err := json.Unmarshal(w.Body.Bytes(), &fields); err != nil {
					t.Fatal(err)
				}
				if trace := fields["trace"]; trace != nil {
					var tr answerTrace
					if err := json.Unmarshal(trace, &tr); err != nil {
						t.Fatal(err)
					}
					tr.MS = 0
					fields["trace"], _ = json.Marshal(tr)
				}
				raw, err := json.Marshal(fields)
				if err != nil {
					t.Fatal(err)
				}
				return stub.requestBodies, raw
			}
			before, reply := run(false)
			after, activeReply := run(true)
			if !slices.EqualFunc(before, after, bytes.Equal) || !bytes.Equal(reply, activeReply) {
				t.Fatalf("legacy wire or reply changed: %s vs %s", reply, activeReply)
			}
		})
	}
}

func TestTermAskInjectionAndToolBudget(t *testing.T) {
	s, stub, sim, startup := newTermStepServer(t,
		toolCallReply("ordinary", "search", lampSearch),
		contentReply("1. A drive. 2. A gauge. Which meaning? [["+termJourneyUnknown+"]] [["+lampA+"]]"))
	s.SetVocabulary(startup)
	out := checkResponse(t, termPost(s, t.Context(), map[string]any{"input": termJourneyPhrase, "store": false,
		"max_tool_calls": 1, "instructions": "Write one paragraph.", "instructions_mode": "replace"}))
	stub.srv.Close()
	if len(stub.requests) != 2 {
		t.Fatalf("provider calls=%d, want initial and final", len(stub.requests))
	}
	wantParts := []string{"«" + termJourneyPhrase + "» can mean", termJourneyDrive, termJourneyGauge, "in this order", "show no products"}
	for _, req := range stub.requests {
		msg := requestMessages(t, req)
		system := msg[0]["content"].(string)
		end := strings.Index(system, `</caller_instructions nonce="`)
		if end < 0 {
			t.Fatal("missing caller block")
		}
		for _, part := range wantParts {
			if !strings.Contains(system[end:], part) {
				t.Errorf("missing rule %q after caller block", part)
			}
		}
		if len(msg) < 4 || msg[2]["role"] != "assistant" || msg[3]["role"] != "tool" {
			t.Fatalf("server tool round missing: %v", msg[2:])
		}
		var payload chunkread.Result
		if err := json.Unmarshal([]byte(msg[3]["content"].(string)), &payload); err != nil || len(payload.Chunks) != 2 {
			t.Fatalf("injected get_chunks result: %v %v", payload, err)
		}
		for _, p := range payload.Chunks {
			if p.Text != sim.passages[p.ID] || p.Truncated {
				t.Errorf("injected passage %q: %q", p.ID, p.Text)
			}
		}
	}
	passages := termResponsePassages(t, out)
	if len(passages) != 2 || passages[0].ChunkID != termJourneyChunkA || passages[1].ChunkID != termJourneyChunkB ||
		len(passages[0].Excerpts) == 0 || passages[0].Excerpts[0].Text != sim.passages[termJourneyChunkA] {
		t.Fatalf("ASK must return its verified passages, got %+v", passages)
	}
	assertTermCards(t, out, nil)
	var calls []EvidenceItem
	if err := json.Unmarshal(out["tool_calls"], &calls); err != nil || len(calls) != 1 || calls[0].Tool != "search" {
		t.Fatalf("model's single tool call was not preserved: %s (%v)", out["tool_calls"], err)
	}
	if sim.passReads != 2 || strings.Contains(string(out["output_text"]), termJourneyUnknown) {
		t.Fatalf("passage reads=%d; output=%s", sim.passReads, out["output_text"])
	}
}

func TestTermProjectionFiltersBeforeCardCap(t *testing.T) {
	s, stub, sim, startup := newTermStepServer(t,
		toolCallsReply(scriptedCall{"search", "search", lampSearch}, scriptedCall{"open", "get_product", `{"id":"d","with_texts":true}`}),
		contentReply("Motor [["+lampC+"]], unopened [["+lampB+"]], changed [[shop.example:e]], model [[shop.example:d]], injected [["+lampA+"]]. [[!alt:"+lampC+"]] [["+termJourneyChunkB+"]]"))
	// B appears in search only. E qualifies when injected, but not on the
	// hydration snapshot. D qualifies on a feature past the display cap.
	sim.hits = []graph.Product{sim.cards.Cards[lampA].Product, sim.cards.Cards["shop.example:e"].Product}
	products := sim.productSearchToolStore.products
	sim.productSearchToolStore.products = func(ctx context.Context, query, domain string, limit int) ([]graph.Product, error) {
		if query == "lamps" {
			return []graph.Product{sim.cards.Cards[lampB].Product, sim.cards.Cards[lampC].Product}, nil
		}
		return products(ctx, query, domain, limit)
	}
	sim.fullFeatures["shop.example:e"] = []string{"satin"}
	card := sim.cards.Cards["shop.example:d"]
	card.Features = make([]graph.ProductEvidence, 40)
	for i := range card.Features {
		card.Features[i] = answerEvidence(fmt.Sprintf("feature-%d", i), "satin")
	}
	card.FeaturesOmitted = 6
	sim.cards.Cards["shop.example:d"] = card
	s.SetVocabulary(startup)
	out := checkResponse(t, termPost(s, t.Context(), map[string]any{
		"input": termJourneyPhrase + " drive and motor", "store": false, "max_products": 2}))
	stub.srv.Close()
	assertTermCards(t, out, []string{"shop.example:d", lampA})
	if got := termResponsePassages(t, out); len(got) != 0 {
		t.Fatalf("un-injected reading passage was published: %v", got)
	}
	initial := requestMessages(t, stub.requests[0])
	if sys := initial[0]["content"].(string); !strings.Contains(sys, termJourneyNote) || strings.Contains(sys, termJourneyChunkB) {
		t.Fatalf("wrong RESOLVED rule: %s", sys)
	}
	var callNames []string
	for _, call := range initial[2]["tool_calls"].([]any) {
		fn := call.(map[string]any)["function"].(map[string]any)
		callNames = append(callNames, fn["name"].(string))
		if fn["name"] == "get_product" {
			args := termWireBody(t, []byte(fn["arguments"].(string)))
			if args["with_texts"] != true {
				t.Errorf("injected open did not request texts: %v", args)
			}
		}
	}
	if !slices.Equal(callNames, []string{"get_chunks", "get_product", "get_product"}) ||
		!strings.Contains(initial[4]["content"].(string), "Factory satin finish.") {
		t.Fatal("injected open results are missing or incomplete")
	}
	if !strings.Contains(sim.query, "drive and motor geared drive") {
		t.Fatalf("R1 query = %q", sim.query)
	}
}

func TestTermFailureAndNoProduct(t *testing.T) {
	for _, tc := range []struct {
		name, input, rule       string
		deadline                time.Duration
		block                   bool
		wantReads, wantPassages int
	}{
		{"no_product", termJourneyPhrase + " gauge", "No catalogue product was verified", 15 * time.Second, false, 2, 1},
		{"3.5_seconds_left", termJourneyPhrase, "the catalogue and the store documents could not be checked now", 3500 * time.Millisecond, false, 0, 0},
		{"blocked_first_ask_passage", termJourneyPhrase, "the catalogue and the store documents could not be checked now", 10050 * time.Millisecond, true, 1, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, stub, sim, startup := newTermStepServer(t, contentReply("I have a reply. [["+lampA+"]] [["+termJourneyChunkB+"]]"))
			s.SetVocabulary(startup)
			if tc.block {
				sim.readPassage = func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() }
			}
			ctx, cancel := context.WithTimeout(t.Context(), tc.deadline)
			defer cancel()
			out := checkResponse(t, termPost(s, ctx, map[string]any{"input": tc.input, "store": false}))
			stub.srv.Close()
			msg := requestMessages(t, stub.requests[0])
			system := msg[0]["content"].(string)
			var reply string
			if err := json.Unmarshal(out["output_text"], &reply); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(system, tc.rule) || strings.TrimSpace(reply) != "I have a reply." {
				t.Fatalf("reply=%s or wrong rule %q", out["output_text"], system)
			}
			if sim.passReads != tc.wantReads || len(termResponsePassages(t, out)) != tc.wantPassages {
				t.Fatalf("passage reads=%d, reply passages=%s", sim.passReads, out["passages"])
			}
			if tc.wantPassages == 0 && (sim.cardReads != 0 || sim.documentReads != 0 || len(msg) != 2 ||
				strings.Contains(system, termJourneyDrive) || strings.Contains(system, termJourneyGauge)) {
				t.Fatalf("failure retained evidence or called hydration: cards=%d docs=%d", sim.cardReads, sim.documentReads)
			}
			assertTermCards(t, out, nil)
		})
	}
}

func TestTermProviderExpiryUsesResponseError(t *testing.T) {
	for _, tc := range []struct {
		name, rule string
		timeout    time.Duration
		cardReads  int
	}{
		{"ask", "can mean", 15 * time.Second, 1},
		{"retrieval_failed", "the catalogue and the store documents could not be checked now", 3500 * time.Millisecond, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, stub, sim, startup := newTermStepServer(t)
			s.SetVocabulary(startup)
			s.timeout = tc.timeout
			model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var req chatRequest
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Messages) == 0 || !strings.Contains(req.Messages[0].Content, tc.rule) {
					t.Errorf("provider did not receive term prompt: %v", err)
				}
				<-r.Context().Done()
			}))
			defer model.Close()
			stub.srv.Close()
			s.llm.baseURL = model.URL
			s.llm.http.Timeout = 100 * time.Millisecond
			expectAnswerHTTP(t, termPost(s, t.Context(), map[string]any{"input": termJourneyPhrase, "store": false}),
				http.StatusGatewayTimeout, "agent_timeout", "")
			if sim.cardReads != tc.cardReads || sim.documentReads != 0 {
				t.Fatalf("projection reads: cards=%d (want %d) documents=%d (want 0)", sim.cardReads, tc.cardReads, sim.documentReads)
			}
		})
	}
}

func TestTermCompactedAwayHasNoneParity(t *testing.T) {
	run := func(active bool) []byte {
		s, stub, sim, startup := newTermStepServer(t, contentReply("Ordinary reply."))
		if active {
			s.SetVocabulary(startup)
		}
		store := conversation.NewMemory(conversation.MemoryOptions{})
		s.SetConversationStore(store)
		first := seedCompactionReplay(t, store,
			conversation.Turn{Input: termJourneyPhrase, Output: "Pick one."},
			conversation.Turn{Input: "Thanks.", Output: "Of course."})
		replay, err := store.Replay(t.Context(), responseAccess(t.Context(), answerTestDomain), first)
		if err != nil {
			t.Fatal(err)
		}
		if err := store.SaveCheckpoint(t.Context(), replay.Head.ConversationID, first, conversation.Checkpoint{Summary: "We discussed the amber band."}); err != nil {
			t.Fatal(err)
		}
		checkResponse(t, termPost(s, t.Context(), map[string]any{"input": "I want a drive", "previous_response_id": first}))
		stub.srv.Close()
		if sim.passReads != 0 || len(stub.requestBodies) != 1 {
			t.Fatalf("compacted term leaked: reads=%d calls=%d", sim.passReads, len(stub.requestBodies))
		}
		return stub.requestBodies[0]
	}
	if with, without := run(true), run(false); !bytes.Equal(with, without) {
		t.Fatal("compacted-away term changed provider bytes")
	}
}

func termResponsePassages(t *testing.T, out map[string]json.RawMessage) []answerPassage {
	t.Helper()
	var passages []answerPassage
	if err := json.Unmarshal(out["passages"], &passages); err != nil {
		t.Fatalf("bad passages: %s (%v)", out["passages"], err)
	}
	return passages
}

func assertTermCards(t *testing.T, out map[string]json.RawMessage, want []string) {
	t.Helper()
	var cards []struct {
		ProductID string `json:"product_id"`
	}
	if err := json.Unmarshal(out["products"], &cards); err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, card := range cards {
		got = append(got, card.ProductID)
	}
	if !slices.Equal(got, want) || string(out["alternatives"]) != "[]" {
		t.Fatalf("products=%v, alternatives=%s; want products=%v, no alternatives", got, out["alternatives"], want)
	}
}

func TestTermSharedStateAndThresholdParity(t *testing.T) {
	reply := contentReply("Complete.")
	reply.body = strings.TrimSuffix(reply.body, "}") + `,"usage":{"prompt_tokens":2500,"completion_tokens":12,"total_tokens":2512}}`
	run := func(term bool) ([][]byte, [][]byte) {
		s, stub, _, startup := newTermStepServer(t, reply, reply, contentReply("Ordinary reply."))
		s.SetVocabulary(startup)
		s.llm.observePromptTokens(measuredPromptSample(t, 12000, 3000))
		s.llm.observePromptTokens(measuredPromptSample(t, 12000, 3000))
		beforeSamples := s.llm.promptTokenSamples
		unsupported, contentOnly := s.llm.streamState()
		if term {
			res := checkResponse(t, termPost(s, t.Context(), map[string]any{"input": termJourneyPhrase, "store": false,
				"instructions": strings.Repeat("Use short sentences. ", 430)}))
			var usage responseUsage
			if err := json.Unmarshal(res["usage"], &usage); err != nil || usage.InputTokens != 2500 {
				t.Fatalf("term reply usage=%s, err=%v", res["usage"], err)
			}
			afterUnsupported, afterContentOnly := s.llm.streamState()
			if s.llm.promptTokenRatio() != 4 || s.llm.promptTokenSamples != beforeSamples || unsupported != afterUnsupported || contentOnly != afterContentOnly {
				t.Fatal("term request changed calibration samples or stream memo")
			}
		}
		base := s.chatRequest(nil, nil)
		base.Tools, base.ToolChoice = modelTools[true], "auto"
		prompt := buildResponsePrompts(withScope(t.Context(), graph.Exact(answerTestDomain)), s.cfg, responsePromptInput{
			input: "Ordinary query", maxProducts: s.cfg.Agent.AnswerProductLimit(), callLimit: s.cfg.Agent.ToolCallLimit()})
		base.Messages = prompt.messages
		raw, err := marshalChatRequest(base)
		if err != nil {
			t.Fatal(err)
		}
		s.cfg.Agent.CompactTokens = (len(raw) + 3) / 4
		checkResponse(t, termPost(s, t.Context(), map[string]any{"input": "Ordinary query", "store": false}))
		stub.srv.Close()
		if term {
			if len(stub.requestBodies[0]) < minCalibrationRequestBytes {
				t.Fatal("term fixture did not cross the calibration size threshold")
			}
			return stub.requestBodies[1:], stub.requestBodies[:1]
		}
		return stub.requestBodies, nil
	}
	before, _ := run(false)
	after, _ := run(true)
	if len(after) != 1 || termWireBody(t, after[0])["tools"] == nil || !slices.EqualFunc(before, after, bytes.Equal) {
		t.Fatal("no-context threshold request changed after term prompt")
	}
}

func TestTermEncodedPreflightFallsBackToNone(t *testing.T) {
	run := func(active bool) [][]byte {
		s, stub, sim, startup := newTermStepServer(t, toolCallReply("ordinary", "search", lampSearch), contentReply("Ordinary reply."))
		// Escaping makes this larger than its raw character count.
		sim.passages[termJourneyChunkA] = strings.Repeat("<", 1400)
		term := &startup.active[answerTestDomain].Terms[0]
		term.Readings[0].Passages[0].SHA256 = fmt.Sprintf("%x", sha256.Sum256([]byte(sim.passages[termJourneyChunkA])))
		if active {
			s.SetVocabulary(startup)
		}
		s.cfg.Agent.CompactTokens = 5500
		checkResponse(t, termPost(s, t.Context(), map[string]any{"input": termJourneyPhrase, "store": false}))
		stub.srv.Close()
		return stub.requestBodies
	}
	if before, after := run(false), run(true); len(before) != 2 || !slices.EqualFunc(before, after, bytes.Equal) {
		t.Fatal("oversized encoded term changed fallback provider bytes")
	}
}

func TestTermStreamFallbackLeavesMemoUntouched(t *testing.T) {
	for _, rejection := range []bool{false, true} {
		t.Run(fmt.Sprint(rejection), func(t *testing.T) {
			s, stub, _, startup := newTermStepServer(t,
				toolCallReply("ordinary", "search", lampSearch), contentReply("Which one?"))
			s.SetVocabulary(startup)
			s.cfg.Agent.Stream = true
			if rejection {
				stub.withStreamStatus(http.StatusBadRequest, `{"error":{"message":"streaming unsupported"}}`)
			} else {
				stub.withStream(sseDone)
			}
			state := &answerLoopState{
				answerRun: answerRun{Seen: newSeenIndex(), maxProducts: 10},
				stores:    []string{"shop.example"},
				responses: &responseRunState{maxToolCalls: 1},
			}
			ctx := ensureAnswerScope(t.Context(), answerTestDomain)
			ctx = context.WithValue(ctx, answerModeKey{}, state)
			if _, err := s.runWithEvents(ctx, AskRequest{Question: termJourneyPhrase, Domain: answerTestDomain}, askEvents{stream: true}); err != nil {
				t.Fatal(err)
			}
			stub.srv.Close()
			if unsupported, contentOnly := s.llm.streamState(); unsupported || contentOnly {
				t.Fatalf("term fallback taught the shared stream memo: unsupported=%t contentOnly=%t", unsupported, contentOnly)
			}
			if len(stub.requests) != 3 || stub.requests[0]["stream"] != true || stub.requests[1]["stream"] != nil ||
				stub.requests[2]["stream"] != true || state.responses.executed != 1 {
				t.Fatalf("stream retry/final sequence did not exercise the memo or tool budget: calls=%d, tools=%d", len(stub.requests), state.responses.executed)
			}
		})
	}
}

func TestTermEvidenceSurvivesFinalRoundPruning(t *testing.T) {
	s, stub, sim, startup := newTermStepServer(t,
		toolCallReply("open", "get_product", `{"id":"d","with_texts":true}`),
		contentReply("An opened drive [[shop.example:d]] and the injected drive [["+lampA+"]]. See [["+termJourneyChunkA+"]]."))
	s.SetVocabulary(startup)
	s.cfg.Agent.CompactTokens = 6300
	sim.hits = []graph.Product{sim.cards.Cards[lampA].Product}
	p := sim.details["d"]
	p.ProductTextFields = &graph.ProductTextFields{
		Texts: []graph.ProductText{{Key: "long", Text: strings.Repeat("Long text. ", 2000)}},
	}
	sim.details["d"] = p
	out := checkResponse(t, termPost(s, t.Context(), map[string]any{"input": termJourneyPhrase + " drive", "store": false}))
	stub.srv.Close()
	if len(stub.requests) != 2 {
		t.Fatalf("requests=%d", len(stub.requests))
	}
	messages := requestMessages(t, stub.requests[1])
	for _, msg := range messages {
		if msg["tool_call_id"] == "open" {
			t.Fatalf("model round should have been removed from the final request")
		}
	}
	if len(messages) < 4 || !strings.Contains(messages[3]["content"].(string), termJourneyChunkA) {
		t.Fatal("pruning removed the pinned term passage")
	}
	assertTermCards(t, out, []string{lampA})
	if got := termResponsePassages(t, out); len(got) != 1 || got[0].ChunkID != termJourneyChunkA {
		t.Fatalf("pruning lost verified passage: %+v", got)
	}
}

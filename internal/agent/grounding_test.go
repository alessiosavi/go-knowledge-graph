package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/alessiosavi/go-knowledge-graph/internal/graph"
)

// Synthetic fixtures reproduce the two independent contexts without archiving
// customer documents, model traffic or catalogue records.
func terminologyStore() *answerHTTPStore {
	st := answerJourneyStore()
	st.chunks = []graph.ChunkSearchRow{
		{ID: "noise", Domain: "catalog", DocID: "other", Text: "Il colore rosso."},
		{ID: "chunk-a", Domain: "catalog", DocID: "doc-a", Text: "Anello rosso sul micromotore. Aumenta la velocità e riduce la coppia."},
		{ID: "copy", Domain: "catalog", DocID: "doc-a", Text: "Anello rosso sul micromotore. Aumenta la velocità e riduce la coppia."},
		{ID: "chunk-b", Domain: "catalog", DocID: "doc-b", Text: "L’anello rosso riguarda la tenuta del mandrino e la nebulizzazione."},
	}
	return st
}

func TestAnswerStructuredEvidenceParity(t *testing.T) {
	for _, structured := range []bool{false, true} {
		st := terminologyStore()
		s, stub := newAnswerHTTPServer(t, st, 3, toolCallReply("find", "search", `{"query":"rosso","kind":"product","limit":3}`), contentReply("1:5 ISO 25 NiTi [["+lampA+"]]"))
		var answer string
		if structured {
			r := performAnswerJourney(t, s, `{"question":"Anello rosso","domain":"catalog"}`)
			if len(r.Products) != 0 || len(r.Passages) != 2 {
				t.Errorf("products=%d passages=%d", len(r.Products), len(r.Passages))
			}
			answer = r.Summary
		} else {
			r, err := s.Ask(context.Background(), AskRequest{Question: "Anello rosso", Domain: "catalog"})
			if err != nil {
				t.Fatal(err)
			}
			answer = r.Answer
		}
		stub.srv.Close()
		if len(stub.requestBodies) != 2 {
			t.Fatal("unexpected turn count", len(stub.requestBodies))
		}
		var req chatRequest
		if err := json.Unmarshal(stub.requestBodies[1], &req); err != nil {
			t.Fatal(err)
		}
		visible := req.Messages[len(req.Messages)-1].Content
		for _, token := range []string{"micromotore", "mandrino"} {
			if strings.Count(visible, token) != 1 || !strings.Contains(answer, token) {
				t.Errorf("structured=%t missing %s in evidence or answer %q", structured, token, answer)
			}
		}
		if strings.Contains(answer, "1:5") || strings.Contains(answer, "ISO 25") || strings.Contains(answer, "NiTi") {
			t.Errorf("unsupported draft %q", answer)
		}
	}
}

func TestEvidenceSurvivesProductSaturation(t *testing.T) {
	st := terminologyStore()
	st.products = func(context.Context, string, string, int) ([]graph.Product, error) {
		var products []graph.Product
		for i := range 100 {
			products = append(products, graph.Product{ID: fmt.Sprint(i), Title: strings.Repeat("<&", 200), Brand: strings.Repeat("X", 100), Domain: "catalog"})
		}
		return products, nil
	}
	s := &Server{store: st}
	ctx := s.evidenceContext(withDomain(t.Context(), "catalog"), "Anello rosso", nil)
	v, err := s.toolSearch(ctx, json.RawMessage(`{"query":"rosso","kind":"product","limit":100}`))
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(v)
	out := v.(searchOut)
	c, _ := json.Marshal(out.Context)
	if len(b) > toolResultCap || len(c) > 4096 || len(out.Context) < 2 || out.Context[0].ID != "chunk-a" || out.Context[1].ID != "chunk-b" || len(out.Hits) == 0 || out.Context[0].Provenance == nil {
		t.Fatal(len(b), string(c))
	}
}

func TestSharedEvidenceConcurrentSearchReuse(t *testing.T) {
	st := terminologyStore()
	var calls atomic.Int32
	st.products = func(context.Context, string, string, int) ([]graph.Product, error) { calls.Add(1); return nil, nil }
	s := &Server{store: st}
	ctx := s.evidenceContext(withDomain(t.Context(), "catalog"), "Anello rosso", nil)
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			v, err := s.toolSearch(ctx, json.RawMessage(lampSearch))
			if err != nil || len(v.(searchOut).Context) == 0 {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if calls.Load() != 1 || st.chunkRead.Load() != 1 {
		t.Fatal(calls.Load(), st.chunkRead.Load())
	}
}

type faultStore struct {
	*answerHTTPStore
	read func(context.Context, string) ([]graph.ChunkSearchRow, error)
}

func (s *faultStore) ChunkTextSearchInWindow(ctx context.Context, q string, _ graph.Scope, _ int, _ graph.DateWindow) ([]graph.ChunkSearchRow, error) {
	return s.read(ctx, q)
}
func TestFollowUpUsesResolvedContext(t *testing.T) {
	st := &faultStore{answerHTTPStore: answerJourneyStore()}
	st.read = func(ctx context.Context, q string) ([]graph.ChunkSearchRow, error) {
		if !strings.Contains(q, st.cards.Cards[lampA].Title) || !strings.HasSuffix(q, "Weight?") || strings.Contains(q, "999") {
			t.Error(q)
		}
		return nil, nil
	}
	s := &Server{store: st}
	ctx := s.evidenceContext(withDomain(t.Context(), "catalog"), "Weight?", &answerLoopState{answerRun: answerRun{Seen: newSeenIndex()}, stores: []string{"shop.example"}, conversation: &AnswerContext{ProductIDs: []string{lampA}, History: []HistoryTurn{{Role: "assistant", Text: "999 kg"}}}})
	if _, err := s.toolSearch(ctx, json.RawMessage(lampSearch)); err != nil {
		t.Fatal(err)
	}
}
func TestOptionalRetrievalTimeoutPreservesExactResults(t *testing.T) {
	for _, failure := range []string{"rate limit", "timeout", "cancel"} {
		t.Run(failure, func(t *testing.T) {
			st := &faultStore{answerHTTPStore: answerJourneyStore()}
			st.read = func(ctx context.Context, q string) ([]graph.ChunkSearchRow, error) {
				if failure == "rate limit" {
					return nil, errors.New("rate limited")
				}
				<-ctx.Done()
				return nil, ctx.Err()
			}
			s := &Server{store: st}
			parent, cancel := context.WithCancel(t.Context())
			defer cancel()
			ctx := s.evidenceContext(withDomain(parent, "catalog"), "lamps", nil)
			if failure == "cancel" {
				cancel()
			}
			v, err := s.toolSearch(ctx, json.RawMessage(lampSearch))
			if failure == "cancel" {
				if !errors.Is(err, context.Canceled) {
					t.Fatal(err)
				}
				return
			}
			if err != nil || !v.(searchOut).Incomplete || v.(searchOut).Hits[0].ProductID != lampA {
				t.Fatal(v, err)
			}
		})
	}
}

func TestSupportedAttributeWithoutDocument(t *testing.T) {
	for _, tc := range []struct {
		value             string
		conflict, allowed bool
	}{{"120 g", false, true}, {"120 kg", false, false}, {"120 g", true, false}} {
		st := answerJourneyStore()
		st.detail.Features[0].Conflict = tc.conflict
		p := proposal{Sections: []assertion{{Kind: "attribute", Product: lampA, Field: "weight", Value: tc.value}}}
		raw, _ := json.Marshal(p)
		s, _ := newAnswerHTTPServer(t, st, 3, toolCallsReply(scriptedCall{"search", "search", lampSearch}, scriptedCall{"open", "get_product", `{"id":"a"}`}), contentReply(string(raw)))
		r := performAnswerJourney(t, s, `{"question":"Lamp A weight","domain":"catalog"}`)
		if (len(r.Products) == 1) != tc.allowed || strings.Contains(r.Summary, tc.value) != tc.allowed || tc.allowed && !strings.Contains(r.Summary, "catalogue only") {
			t.Errorf("%+v => %s, %d", tc, r.Summary, len(r.Products))
		}
	}
}
func TestProductMeaningDoesNotConfirmExpression(t *testing.T) {
	st := terminologyStore()
	st.detail.Features = []graph.ProductEvidence{answerEvidence("colour", "rosso")}
	s, _ := newAnswerHTTPServer(t, st, 3, toolCallsReply(scriptedCall{"search", "search", lampSearch}, scriptedCall{"open", "get_product", `{"id":"a"}`}), contentReply(`{"evidence_sections":[{"kind":"identity","product":"a"},{"kind":"attribute","product":"a","field":"colour","value":"rosso"}]}`))
	r := performAnswerJourney(t, s, `{"question":"Anello rosso","domain":"catalog"}`)
	if len(r.Products) > 0 || len(r.Passages) != 2 || strings.Contains(r.Summary, "Lamp") {
		t.Fatal(r.Summary)
	}
}
func TestAmbiguousTerminologyWithoutProductEvidence(t *testing.T) {
	s, _ := newAnswerHTTPServer(t, terminologyStore(), 3, toolCallReply("find", "search", lampSearch), contentReply(`{"evidence_sections":[{"kind":"excerpt","sources":["missing"]}]}`))
	r := performAnswerJourney(t, s, `{"question":"Anello rosso","domain":"catalog"}`)
	if len(r.Products) != 0 || len(r.Passages) != 2 || !strings.Contains(r.Summary, "?") {
		t.Fatal(r.Summary)
	}
}
func TestEvidenceVisibilityAfterTranscriptTrimming(t *testing.T) {
	s := &Server{store: terminologyStore()}
	ctx := s.evidenceContext(withDomain(t.Context(), "catalog"), "Anello rosso", nil)
	e := evidenceFor(ctx)
	r, err := s.toolSearch(ctx, json.RawMessage(lampSearch))
	if err != nil {
		t.Fatal(err)
	}
	e.visible = []visibleTool{{"search", r}, {"get_product", productDetailOut{ProductDetailWithMentions: answerJourneyStore().detail}}}
	e.retain([]chatMessage{{Role: "tool"}})
	e.commitVisible()
	if len(e.seen.opened) != 0 || !e.seen.Chunk("chunk-a") {
		t.Fatal("ledger retained a removed record or lost a visible passage")
	}
}
func TestNoAdditionalVerificationModelTurn(t *testing.T) {
	s, stub := newAnswerHTTPServer(t, terminologyStore(), 1, toolCallReply("find", "search", lampSearch), contentReply(`{"evidence_sections":[{"kind":"identity","product":"a"}]}`))
	r, err := s.Ask(t.Context(), AskRequest{Question: "Anello rosso", Domain: "catalog"})
	stub.srv.Close()
	if err != nil || len(stub.requestBodies) != 2 || !strings.Contains(r.Answer, "mandrino") {
		t.Fatal(err, r.Answer, len(stub.requestBodies))
	}
}
func TestCallerFormatAndStreamingCompatibility(t *testing.T) {
	// Exercise the real negotiated and deprecated stream handlers with a
	// provider that returns an unverified claim in its last delta.
	for _, route := range []string{"/v1/agent/ask", "/v1/agent/ask/stream"} {
		s, stub := newAnswerHTTPServer(t, terminologyStore(), 3, toolCallReply("find", "search", lampSearch), contentReply("1:5 ISO 25 NiTi"))
		s.cfg.Agent.Stream = true
		stub.withStream(sseTool(0, "find", "search", lampSearch), sseFinish("tool_calls"), sseDone).withStream(sseContent("1:5 ISO 25 NiTi"), sseFinish("stop"), sseDone)
		req := httptest.NewRequest("POST", route, strings.NewReader(`{"question":"Anello rosso","domain":"catalog","instructions":"Use short paragraphs."}`))
		req.Header.Set("Accept", "text/event-stream")
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		h := s.AskHandler()
		if route != "/v1/agent/ask" {
			h = s.StreamHandler()
		}
		h.ServeHTTP(w, req)
		body := w.Body.String()
		if w.Code != 200 || strings.Contains(body, "NiTi") || !strings.Contains(body, "mandrino") || strings.Index(body, "event: tool") >= strings.Index(body, "event: delta") {
			t.Errorf("%s %d %.500s", route, w.Code, body)
		}
	}
}

func TestOrdinaryWordAndProductInterpretation(t *testing.T) {
	st := &discoveryStore{}
	st.chunks = []graph.ChunkSearchRow{{ID: "ordinary", DocID: "dictionary", Domain: "shop", Text: "Stone is a solid material."}}
	s := &Server{store: st}
	ctx := s.evidenceContext(withDomain(t.Context(), "shop"), "stone", nil)
	v, err := s.toolSearch(ctx, json.RawMessage(`{"query":"stone","kind":"product"}`))
	if err != nil {
		t.Fatal(err)
	}
	out := v.(searchOut)
	if len(out.Suggestions) != 1 || len(out.Hits) != 1 || len(out.Context) != 1 {
		t.Fatal(out)
	}
	e := evidenceFor(ctx)
	e.visible = []visibleTool{{"search", out}}
	answer := e.validate(ctx, "Sto-Ne [[shop.com:2]]", true)
	if strings.Contains(answer, "Sto-Ne") || !strings.Contains(answer, "solid material") {
		t.Fatal(answer)
	}
}

type chainStore struct {
	*answerHTTPStore
	broken bool
	mode   string
	reads  atomic.Int32
}

func (s *chainStore) EvidenceMode() string { return s.mode }
func (s *chainStore) SearchEvidence(ctx context.Context, r graph.EvidenceRequest) ([]graph.EvidenceEdge, error) {
	s.reads.Add(1)
	if len(r.Passages) != 1 || r.Passages[0] != "chunk-a" || r.Scope.Root != "catalog" {
		return nil, errors.New("missing direct anchor")
	}
	return []graph.EvidenceEdge{
		{From: "a", To: "b", Type: "SUPPLIES", Confirmed: true, Hop: 1, Passage: s.chunks[0]},
		{From: "b", To: "c", Type: "POWERS", Confirmed: !s.broken, Hop: 2, Passage: graph.ChunkSearchRow{ID: "chunk-b", Domain: "catalog", DocID: "doc-b", Text: "The converter powers the display."}},
	}, nil
}
func TestAgentEvidenceMode(t *testing.T) {
	for _, tc := range []struct {
		mode      string
		reads     int32
		secondHop bool
	}{
		{"", 0, false},
		{"graph_one_hop", 1, false},
		{"graph_two_hop", 1, true},
	} {
		for _, structured := range []bool{false, true} {
			t.Run(fmt.Sprintf("mode=%q/structured=%t", tc.mode, structured), func(t *testing.T) {
				st := &chainStore{answerHTTPStore: answerJourneyStore(), mode: tc.mode}
				st.chunks = []graph.ChunkSearchRow{{ID: "chunk-a", Domain: "catalog", DocID: "doc-a", Text: "The power unit supplies the converter."}}
				s, stub := newAnswerHTTPServer(t, st.answerHTTPStore, 3, toolCallReply("find", "search", lampSearch), contentReply(`{"evidence_sections":[{"kind":"chain","sources":["chunk-a","chunk-b"]}]}`))
				s.store = st
				var text string
				if structured {
					text = performAnswerJourney(t, s, `{"question":"power unit","domain":"catalog"}`).Summary
				} else {
					r, err := s.Ask(t.Context(), AskRequest{Question: "power unit", Domain: "catalog"})
					if err != nil {
						t.Fatal(err)
					}
					text = r.Answer
				}
				stub.srv.Close()
				if st.reads.Load() != tc.reads || !strings.Contains(text, "converter") || strings.Contains(text, "display") != tc.secondHop {
					t.Fatalf("graph reads=%d, answer=%q", st.reads.Load(), text)
				}
			})
		}
	}
}

func TestMultiHopClaimRequiresEveryEdge(t *testing.T) {
	for _, broken := range []bool{false, true} {
		st := &chainStore{answerHTTPStore: answerJourneyStore(), broken: broken, mode: "graph_two_hop"}
		st.chunks = []graph.ChunkSearchRow{{ID: "chunk-a", Domain: "catalog", DocID: "doc-a", Text: "The power unit supplies the converter."}}
		for i := range 19 {
			id := fmt.Sprintf("partial-%d", i)
			st.chunks = append(st.chunks, graph.ChunkSearchRow{ID: id, DocID: id, Domain: "catalog", Text: "power " + id})
		}
		s, _ := newAnswerHTTPServer(t, st.answerHTTPStore, 3, toolCallReply("find", "search", lampSearch), contentReply(`{"evidence_sections":[{"kind":"chain","sources":["chunk-a","chunk-b"]}]}`))
		s.store = st
		r := performAnswerJourney(t, s, `{"question":"power unit","domain":"catalog"}`)
		if strings.Contains(r.Summary, "display") == broken || len(r.Passages) != map[bool]int{true: 1, false: 2}[broken] {
			t.Fatal(broken, r.Summary, len(r.Passages))
		}
	}
}

func TestVisibleEvidenceInNaturalQuestions(t *testing.T) {
	for _, tc := range []struct {
		q, draft string
		want     string
		format   bool
	}{
		{"Cosa significa anello rosso?", "1:5 ISO 25", "mandrino", false},
		{"Cosa significa anello rosso?", `{"result":"1:5 ISO 25"}`, "micromotore", true},
		{"Cosa significa anello rosso?", `{"evidence_sections":[{"kind":"excerpt","sources":["chunk-b"]}]}`, "mandrino", true},
	} {
		s, stub := newAnswerHTTPServer(t, terminologyStore(), 3, toolCallReply("find", "search", lampSearch), contentReply(tc.draft))
		r := AskRequest{Question: tc.q, Domain: "catalog"}
		if tc.format {
			r.instructions = "Use JSON."
		}
		out, err := s.Ask(t.Context(), r)
		stub.srv.Close()
		if err != nil || !strings.Contains(out.Answer, tc.want) || strings.Contains(out.Answer, "1:5") || tc.format != json.Valid([]byte(out.Answer)) {
			t.Fatal(tc, err, out.Answer)
		}
	}
}
func TestLegacySpecificationNeedsMatchingProduct(t *testing.T) {
	for _, claim := range []string{"Lamp A [[a]] weighs 120 kg.", "Lamp B [[b]] weighs 120 g.", "Lamp A [[a]] weighs 220 g."} {
		s, _ := newAnswerTestServer(t, answerJourneyProductDetailsStore(), 3, toolCallsReply(scriptedCall{"search", "search", lampSearch}, scriptedCall{"first", "get_product", `{"id":"a"}`}, scriptedCall{"second", "get_product", `{"id":"b"}`}), contentReply(claim))
		s.cfg.Agent.AnswerEnabled = true
		r := performAnswerJourney(t, s, `{"question":"Compare lamps","domain":"catalog"}`)
		if len(r.Products) != 0 || !strings.Contains(r.Summary, "?") {
			t.Fatal(claim, r.Summary)
		}
	}
}

func TestIndependentPassageReuseAcrossEntityQueries(t *testing.T) {
	st := terminologyStore()
	s := &Server{store: st}
	ctx := s.evidenceContext(withDomain(t.Context(), "catalog"), "Anello rosso", nil)
	for _, arg := range []string{
		`{"query":"one","kind":"entity"}`,
		`{"query":"two","kind":"entity"}`,
		`{"query":"two","kind":"entity","since":"2024-01-01"}`,
	} {
		got, err := s.toolSearch(ctx, json.RawMessage(arg))
		if err != nil || len(got.(searchOut).Context) == 0 {
			t.Fatal(err)
		}
	}
	if n := st.chunkRead.Load(); n != 2 {
		t.Fatalf("passage reads=%d, want one per date window", n)
	}
}

func TestCoordinatedSearchHonorsEntityLimits(t *testing.T) {
	st := answerJourneyStore()
	st.products = func(context.Context, string, string, int) ([]graph.Product, error) { return nil, nil }
	for i := range 40 {
		st.entities = append(st.entities, graph.EntitySearchRow{ID: fmt.Sprint(i), Domain: "catalog", Name: fmt.Sprintf("part %d", i)})
	}
	s := &Server{store: st}
	ctx := s.evidenceContext(withDomain(t.Context(), "catalog"), "part", nil)
	for _, tc := range []struct {
		kind        string
		limit, want int
	}{{"entity", 10, 10}, {"entity", 11, 11}, {"entity", 0, 20}, {"entity", 30, 30}, {"auto", 20, 20}} {
		raw := fmt.Sprintf(`{"query":"part","kind":%q,"limit":%d}`, tc.kind, tc.limit)
		v, err := s.toolSearch(ctx, json.RawMessage(raw))
		if err != nil {
			t.Fatal(err)
		}
		if got := len(v.(searchOut).Hits); got != tc.want {
			t.Errorf("%s returned %d, want %d", raw, got, tc.want)
		}
	}
	if st.chunkRead.Load() != 1 {
		t.Error("changing entity limits repeated the passage read")
	}
}

func TestPrivateCatalogueParaphraseAndFollowUp(t *testing.T) {
	for _, tc := range []struct {
		question string
		ids      []string
		want     bool
	}{
		{"How heavy is Lamp A?", nil, true},
		{"How heavy is it?", []string{lampA}, true},
		{"How heavy is it?", []string{lampB}, false},
		{"How heavy is it?", []string{lampA, lampB}, false},
		{"How heavy is it?", []string{"shop.example:deleted"}, false},
	} {
		st := answerJourneyStore()
		s, _ := newAnswerHTTPServer(t, st, 3, toolCallsReply(scriptedCall{"search", "search", lampSearch}, scriptedCall{"open", "get_product", `{"id":"a"}`}), contentReply(`{"evidence_sections":[{"kind":"attribute","product":"a","field":"weight","value":"120 g"}]}`))
		req := AnswerRequest{Question: tc.question, Domain: "catalog"}
		if len(tc.ids) > 0 {
			req.Context = &AnswerContext{ProductIDs: tc.ids}
		}
		r := performAnswerJourney(t, s, answerJSON(t, req))
		if (len(r.Products) == 1) != tc.want || strings.Contains(r.Summary, "120 g") != tc.want {
			t.Errorf("%+v => %s", tc, r.Summary)
		}
	}
}

func TestOpenedTitleAllowsItsOwnVisibleDocumentValue(t *testing.T) {
	for _, tc := range []struct {
		text string
		want bool
	}{{"Lamp A weighs 120 g.", true}, {"Lamp B weighs 120 g.", false}, {"Lamp A weighs 120 kg.", false}, {"Lamp A weighs 1120 g.", false}, {"Lamp A weighs 40 g. Lamp B weighs 120 g.", false}, {"Lamp A weighs 40 g and the Lamp A adapter weighs 120 g.", false}} {
		st := answerJourneyStore()
		st.detail.Features = nil
		st.detail.ProductMentionFields = nil
		st.chunks = []graph.ChunkSearchRow{{ID: "chunk-a", DocID: "doc-a", Domain: "catalog", Text: tc.text}}
		s, _ := newAnswerHTTPServer(t, st, 3, toolCallsReply(scriptedCall{"search", "search", lampSearch}, scriptedCall{"open", "get_product", `{"id":"a"}`}), contentReply("Lamp A [[a]] weighs 120 g [[chunk-a]]."))
		out := performAnswerJourney(t, s, `{"domain":"catalog","question":"Compare lamps"}`)
		if (len(out.Products) == 1) != tc.want || strings.Contains(out.Summary, "120 g") != tc.want {
			t.Errorf("%s => %s", tc.text, out.Summary)
		}
	}
}

func TestAmbiguousNameNeedsIndependentCategory(t *testing.T) {
	for _, q := range []string{"luna della sera", "luna with light"} {
		s := newSeenIndex()
		s.question = terms(q)
		if s.supportsName("luna", graph.Product{Category: "Casa della luce with accessory"}) {
			t.Error(q)
		}
	}
}

func TestMultipleSupportedSectionsNeedNoForcedClarification(t *testing.T) {
	s, _ := newAnswerHTTPServer(t, terminologyStore(), 3, toolCallReply("find", "search", lampSearch), contentReply(`{"evidence_sections":[{"kind":"excerpt","sources":["chunk-a"]},{"kind":"excerpt","sources":["chunk-b"]}],"clarify":false}`))
	r, err := s.Ask(t.Context(), AskRequest{Question: "Anello rosso", Domain: "catalog", instructions: "Do not use JSON."})
	if err != nil || strings.Contains(r.Answer, "?") || json.Valid([]byte(r.Answer)) || !strings.Contains(r.Answer, "mandrino") {
		t.Fatal(err, r.Answer)
	}
}

func TestNamedIdentityWithIndependentPassage(t *testing.T) {
	st := answerJourneyStore()
	st.chunks = []graph.ChunkSearchRow{{ID: "chunk-a", Domain: "catalog", DocID: "doc-a", Text: "Description of Lamp A in the guide."}}
	s, _ := newAnswerHTTPServer(t, st, 3, toolCallsReply(scriptedCall{"search", "search", lampSearch}, scriptedCall{"open", "get_product", `{"id":"a"}`}), contentReply(`{"evidence_sections":[{"kind":"identity","product":"a"},{"kind":"excerpt","sources":["chunk-a"]}]}`))
	r := performAnswerJourney(t, s, `{"domain":"catalog","question":"Description of Lamp A"}`)
	if len(r.Products) != 1 || len(r.Passages) != 1 {
		t.Fatal(r.Summary)
	}
}

func TestDirectOpenGroundedFollowUp(t *testing.T) {
	for _, tc := range []struct {
		name, question string
		ids            []string
		fail, want     bool
	}{
		{"single live card", "How heavy is it?", []string{lampA}, false, true},
		{"named directly", "How heavy is Lamp A?", nil, false, true},
		{"unrelated open", "How heavy is it?", []string{lampB}, false, false},
		{"stale card", "How heavy is it?", []string{"shop.example:deleted"}, false, false},
		{"ambiguous cards", "How heavy is it?", []string{lampA, lampB}, false, false},
		{"failed independent read", "How heavy is it?", []string{lampA}, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := answerJourneyStore()
			s, stub := newAnswerHTTPServer(t, st, 3, toolCallReply("open", "get_product", `{"id":"a"}`), contentReply(`{"evidence_sections":[{"kind":"attribute","product":"a","field":"weight","value":"120 g"}]}`))
			if tc.fail {
				s.store = &faultStore{st, func(context.Context, string) ([]graph.ChunkSearchRow, error) { return nil, errors.New("rate limited") }}
			}
			req := AnswerRequest{Question: tc.question, Domain: "catalog"}
			if tc.ids != nil {
				req.Context = &AnswerContext{ProductIDs: tc.ids, History: []HistoryTurn{{Role: "assistant", Text: "999 kg"}}}
			}
			r := performAnswerJourney(t, s, answerJSON(t, req))
			stub.srv.Close()
			if (len(r.Products) == 1) != tc.want || strings.Contains(r.Summary, "120 g") != tc.want || strings.Contains(r.Summary, "999") || len(stub.requestBodies) != 2 {
				t.Fatal(r.Summary, len(r.Products), len(stub.requestBodies))
			}
			if tc.want && st.chunkRead.Load() != 1 {
				t.Fatal("missing independent passage read")
			}
		})
	}
}

func TestJSONFallbackInstructions(t *testing.T) {
	for _, instruction := range []string{"Return a JSON object with exactly one product title in the title field.", "Respond with JSON", "Format: JSON"} {
		s, _ := newAnswerHTTPServer(t, terminologyStore(), 3, toolCallReply("find", "search", lampSearch), contentReply("1:5 ISO 25"))
		r, err := s.Ask(t.Context(), AskRequest{Question: "Anello rosso", Domain: "catalog", instructions: instruction})
		var decoded map[string]string
		if err != nil || json.Unmarshal([]byte(r.Answer), &decoded) != nil || !strings.Contains(decoded["answer"], "mandrino") {
			t.Fatal(instruction, err, r.Answer)
		}
	}
}

func TestSameProductMultipleMeasurements(t *testing.T) {
	for _, tc := range []struct {
		source string
		ok     bool
	}{
		{"Lamp A weighs 120 g and has a 3:1 torque.", true},
		{"Lamp A pesa 120 g e ha un rapporto di 3:1.", true},
		{"Lamp A weighs 120 g and Lamp B has a 3:1 torque.", false},
		{"Lamp A weighs 120 g and the Lamp A adapter has a 3:1 torque.", false},
		{"The Lamp A adapter has a 3:1 torque.", false},
		{"The Lamp A has a 3:1 torque.", true},
		{"Lamp A weighs 120 g and the handle has a 3:1 torque.", false},
		{"Lamp A weighs 120 g and Lamp B weighs 180 g and has a 3:1 torque.", false},
		{"Lamp B weighs 120 g and Lamp A has a 3:1 torque.", true},
		{"Lamp A weighs 120 g. Lamp B has a 3:1 torque.", false},
	} {
		if supportsSpecification(tc.source, "Lamp A", "3:1") != tc.ok {
			t.Error(tc.source)
		}
	}
}

func TestDirectEvidenceVisibility(t *testing.T) {
	st := answerJourneyStore()
	st.chunks = []graph.ChunkSearchRow{{ID: "fresh", DocID: "doc-a", Domain: "catalog", Text: "Lamp A uses a threaded mount."}}
	s := &Server{store: st}
	ctx := s.evidenceContext(withDomain(t.Context(), "catalog"), "Lamp A", nil)
	detail, err := s.toolGetProduct(ctx, json.RawMessage(`{"id":"a","with_mentions":true}`))
	if err != nil {
		t.Fatal(err)
	}
	wire, err := json.Marshal(detail)
	if err != nil || len(wire) > agentResultBudget || !strings.Contains(string(wire), "threaded mount") {
		t.Fatal("missing or oversized independent evidence", err, len(wire))
	}
	e := evidenceFor(ctx)
	e.visible = []visibleTool{{"get_product", detail}}
	e.retain(nil)
	e.commitVisible()
	if e.seen.covered || e.seen.Chunk("fresh") || len(e.seen.opened) != 0 {
		t.Fatal("discarded tool round granted support")
	}
	e.visible = []visibleTool{{"get_product", detail}}
	e.commitVisible()
	if !e.seen.covered || !e.seen.Chunk("fresh") || len(e.seen.opened) != 1 {
		t.Fatal("visible card and passages missing from ledger")
	}
}

func TestDirectOpenRespectsFilteredSearch(t *testing.T) {
	for _, concurrent := range []bool{false, true} {
		st := answerJourneyStore()
		open := scriptedCall{"open", "get_product", `{"id":"a"}`}
		find := scriptedCall{"find", "search", `{"query":"Lamp A","kind":"product","since":"2024-01-01"}`}
		steps := []stubResponse{toolCallsReply(find), toolCallsReply(open)}
		if concurrent {
			steps = []stubResponse{toolCallsReply(open, find)}
		}
		s, stub := newAnswerHTTPServer(t, st, 4, append(steps, contentReply(`{"evidence_sections":[{"kind":"identity","product":"a"}]}`))...)
		r := performAnswerJourney(t, s, `{"domain":"catalog","question":"Lamp A"}`)
		stub.srv.Close()
		if len(r.Products) != 1 || st.chunkRead.Load() != 1 {
			t.Errorf("concurrent=%v, reads=%d, summary=%q", concurrent, st.chunkRead.Load(), r.Summary)
		}
	}
}

func TestReferenceDocumentFollowUp(t *testing.T) {
	for _, tc := range []struct {
		name, tool, snippet string
		ids                 []string
		want                bool
	}{
		{"open only", "get_product", "Lamp A weighs 120 g.", []string{lampA}, true},
		{"chunk only", "get_chunks", "Lamp A weighs 120 g.", []string{lampA}, true},
		{"search", "search", "Lamp A weighs 120 g.", []string{lampA}, true},
		{"other record", "get_product", "Lamp B weighs 180 g.", []string{lampA}, false},
		{"repeated title", "get_product", "Lamp A", []string{lampA}, false},
		{"two live references", "search", "Lamp A weighs 120 g.", []string{lampA, lampB}, false},
		{"stale reference", "search", "Lamp A weighs 120 g.", []string{"shop.example:deleted"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := answerJourneyStore()
			st.detail.Features = nil
			st.detail.ProductMentionFields = nil
			st.chunks = []graph.ChunkSearchRow{{ID: "chunk-a", DocID: "doc-a", Domain: "catalog", Text: tc.snippet}}
			args := `{"id":"a"}`
			if tc.tool == "search" {
				args = lampSearch
			} else if tc.tool == "get_chunks" {
				args = `{"ids":["chunk-a"],"with_products":false}`
			}
			s, stub := newAnswerHTTPServer(t, st, 3, toolCallReply("read", tc.tool, args), contentReply(`{"evidence_sections":[{"kind":"excerpt","sources":["chunk-a"]}]}`))
			r := performAnswerJourney(t, s, answerJSON(t, AnswerRequest{Domain: "catalog", Question: "How heavy is it?", Context: &AnswerContext{ProductIDs: tc.ids, History: []HistoryTurn{{Role: "assistant", Text: "Lamp A weighs 999 kg."}}}}))
			stub.srv.Close()
			if len(stub.requestBodies) != 2 || len(r.Products) != 0 || (len(r.Passages) == 1) != tc.want || strings.Contains(r.Summary, "120 g") != tc.want || strings.Contains(r.Summary, "999") || strings.Contains(r.Summary, "180 g") {
				t.Fatal(r.Summary, len(r.Products), len(r.Passages))
			}
		})
	}
}

func TestDirectEvidenceCardBudget(t *testing.T) {
	st := answerJourneyStore()
	st.detail.Features = nil
	st.detail.ProductMentionFields = nil
	s := &Server{store: st}
	args := json.RawMessage(`{"id":"a"}`)
	ctx := withDomain(t.Context(), "catalog")
	plain, err := s.toolGetProduct(ctx, args)
	if err != nil {
		t.Fatal(err)
	}
	wire, err := json.Marshal(plain)
	if err != nil {
		t.Fatal(err)
	}
	st.detail.Link = strings.Repeat("x", agentResultBudget-len(wire)-64)
	st.chunks = []graph.ChunkSearchRow{{ID: "fresh", DocID: "doc-a", Domain: "catalog", Text: "Lamp A weighs 120 g."}}
	ctx = s.evidenceContext(ctx, "Lamp A", nil)
	fitted, err := s.toolGetProduct(ctx, args)
	if err != nil {
		t.Fatal(err)
	}
	out := fitted.(productDetailOut)
	wire, err = json.Marshal(out)
	if err != nil || len(wire) > agentResultBudget || out.ProductID != lampA || !out.Incomplete || len(out.Context) != 0 || out.independent {
		t.Fatal(err, len(wire), out.Incomplete, len(out.Context), out.independent)
	}
	e := evidenceFor(ctx)
	e.visible = []visibleTool{{"get_product", out}}
	e.commitVisible()
	if e.seen.covered || e.seen.Chunk("fresh") || !e.seen.incomplete || len(e.seen.opened) != 1 {
		t.Fatal("omitted supplement granted coverage or discarded the visible record")
	}
}

func TestFindProductsIdentifierEvidence(t *testing.T) {
	for _, tc := range []struct {
		name, code, kind string
		want             bool
	}{
		{"released code", "AB12345", "code", true},
		{"sentence punctuation", "AB12345", "code", true},
		{"spacing and case", "ab 12345", "code", true},
		{"wrong suffix", "AB123456", "code", false},
		{"prefix", "AB1234", "code", false},
		{"different punctuation", "AB-12345", "code", false},
		{"ordinary feature", "AB12345", "enum", false},
		{"conflict", "AB12345", "code", false},
		{"unreleased", "AB12345", "code", false},
		{"ambiguous", "AB12345", "code", false},
		{"next page", "AB12345", "code", false},
		{"previous page", "AB12345", "code", false},
		{"clipped evidence", "AB12345", "code", false},
		{"unopened", "AB12345", "code", false},
		{"failed passage read", "AB12345", "code", false},
	} {
		for _, structured := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/structured=%t", tc.name, structured), func(t *testing.T) {
				st := answerJourneyStore()
				// Keep the human title distinct from the stub graph ID "a".
				card := st.cards.Cards[lampA]
				card.Title = "Amber Lamp"
				st.cards.Cards[lampA] = card
				st.detail.Title = card.Title
				st.chunks = []graph.ChunkSearchRow{{ID: "chunk-a", DocID: "doc-a", Domain: "catalog", Text: "Assembly instructions for desk lamps."}}
				code := answerEvidence("catalogue_code", tc.code)
				code.Feature.Kind = tc.kind
				code.Conflict = tc.name == "conflict"
				if tc.name == "unreleased" {
					code.ReleaseID = ""
				}
				st.found.Hits = []graph.ProductHit{{Product: st.detail.Product, Evidence: []graph.ProductEvidence{code}}}
				if tc.name == "ambiguous" {
					st.found.Hits = append(st.found.Hits, graph.ProductHit{Product: st.cards.Cards[lampB].Product, Evidence: []graph.ProductEvidence{code}})
				}
				if tc.name == "next page" {
					st.found.Cursor = "more"
				}
				args := `{"feature":"catalogue_code","value":"AB12345"}`
				if tc.name == "previous page" {
					args = `{"feature":"catalogue_code","value":"AB12345","cursor":"prior"}`
				}
				st.found.Hits[0].EvidenceTruncated = tc.name == "clipped evidence"
				replies := []stubResponse{toolCallReply("find", "find_products", args)}
				if tc.name != "unopened" {
					replies = append(replies, toolCallReply("open", "get_product", `{"id":"a"}`))
				}
				replies = append(replies, contentReply(`{"evidence_sections":[{"kind":"identity","product":"a"},{"kind":"attribute","product":"a","field":"weight","value":"120 g"}]}`))
				s, stub := newAnswerHTTPServer(t, st, 4, replies...)
				if tc.name == "failed passage read" {
					s.store = &faultStore{st, func(context.Context, string) ([]graph.ChunkSearchRow, error) { return nil, errors.New("rate limited") }}
				}
				var text string
				question := "What is the weight of SKU AB12345?"
				if tc.name == "sentence punctuation" {
					question = "The SKU is AB12345. How heavy is it?"
				}
				if structured {
					r := performAnswerJourney(t, s, answerJSON(t, AnswerRequest{Domain: "catalog", Question: question}))
					if (len(r.Products) == 1) != tc.want {
						t.Errorf("cards=%d", len(r.Products))
					}
					text = r.Summary
				} else {
					r, err := s.Ask(t.Context(), AskRequest{Domain: "catalog", Question: question})
					if err != nil {
						t.Fatal(err)
					}
					text = r.Answer
				}
				stub.srv.Close()
				if strings.Contains(text, "120 g") != tc.want || strings.Contains(text, card.Title) != tc.want || len(stub.requestBodies) != len(replies) {
					t.Errorf("answer=%q turns=%d", text, len(stub.requestBodies))
				}
				if tc.want && (st.chunkRead.Load() != 1 || !strings.Contains(string(stub.requestBodies[1]), "Assembly instructions")) {
					t.Fatal("expected a single visible independent read on find_products")
				}
			})
		}
	}
}

func TestFindProductsMeaningSharesEvidence(t *testing.T) {
	st := terminologyStore()
	st.texts = func(context.Context, []float64, string, int, []string) (graph.ProductTextSearchResult, error) {
		return graph.ProductTextSearchResult{Hits: []graph.ProductTextHit{{ID: "a", Domain: "catalog", ProductID: lampA, Title: st.detail.Title}}}, nil
	}
	s, stub := newAnswerHTTPServer(t, st, 4, toolCallReply("find", "find_products", `{"query":"Anello rosso"}`), toolCallReply("open", "get_product", `{"id":"a"}`), contentReply(`{"evidence_sections":[{"kind":"identity","product":"a"}]}`))
	emb := &meaningSearchEmbedder{}
	s.emb = emb
	s.cfg.ProductText.Search = true
	r := performAnswerJourney(t, s, `{"domain":"catalog","question":"Anello rosso"}`)
	stub.srv.Close()
	if len(r.Products) != 0 || len(r.Passages) != 2 || st.chunkRead.Load() != 1 || emb.calls.Load() != 1 || !st.textSearchCalled.Load() {
		t.Fatal(r.Summary, len(r.Products), len(r.Passages), st.chunkRead.Load(), emb.calls.Load())
	}
}

func TestInvalidProductSearchDoesNotWaitForPassages(t *testing.T) {
	unblock := make(chan struct{})
	st := &faultStore{answerHTTPStore: answerJourneyStore()}
	st.read = func(ctx context.Context, _ string) ([]graph.ChunkSearchRow, error) {
		select {
		case <-ctx.Done():
			t.Error("argument error waited for passage deadline")
		case <-unblock:
		}
		return nil, nil
	}
	s := &Server{store: st}
	var obs EvalObservation
	ctx := s.evidenceContext(WithEvalObservation(withDomain(t.Context(), "catalog"), &obs), "Lamp A", nil)
	_, err := s.toolFindProducts(ctx, json.RawMessage(`{"query":"Lamp A","feature":"invalid"}`))
	close(unblock)
	if err == nil || len(obs.SearchLegs) != 0 {
		t.Fatal(err, len(obs.SearchLegs))
	}
	e := evidenceFor(ctx)
	e.coordinator.Start("Lamp A", "Lamp A", graph.DateWindow{})()
	if len(obs.SearchLegs) != 0 {
		t.Fatal("late observations were published for an invalid search")
	}
}

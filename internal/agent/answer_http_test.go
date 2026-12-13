package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/alessiosavi/go-knowledge-graph/docs"
	"github.com/alessiosavi/go-knowledge-graph/internal/config"
	"github.com/alessiosavi/go-knowledge-graph/internal/graph"
	"github.com/alessiosavi/go-knowledge-graph/internal/graph/graphtest"
	"github.com/alessiosavi/go-knowledge-graph/internal/search"
	"go.yaml.in/yaml/v4"
)

const validAnswerQuestion = `{"question":"Find lamps","domain":"catalog"}`

type answerHTTPStore struct {
	*answerTestStore
	cards      graph.ProductCards
	docs       map[string]graph.ChunkDocument
	subdomains []string
	domains    func(context.Context, string) (bool, []string, error)
	readCards  func(context.Context) error
	readDocs   func(context.Context) error

	hydratedProducts []string
	hydratedChunks   []string
	cardReads        int
	documentReads    int
	scopeReads       int
}

func (s *answerHTTPStore) ResolveScope(_ context.Context, slug string) (graph.Scope, error) {
	s.scopeReads++
	scope := graph.Exact(slug)
	if slug == answerTestDomain {
		scope.Domains = append(scope.Domains, s.subdomains...)
	}
	return scope, nil
}

func (s *answerHTTPStore) DomainStores(ctx context.Context, domain string) (bool, []string, error) {
	if s.domains != nil {
		return s.domains(ctx, domain)
	}
	return domain == answerTestDomain, []string{"shop.example"}, nil
}

func (s *answerHTTPStore) ProductCards(ctx context.Context, domain string, ids []string, maxFeatures int) (graph.ProductCards, error) {
	if domain != answerTestDomain || (maxFeatures != 40 && maxFeatures != 0) {
		return graph.ProductCards{}, fmt.Errorf("unexpected cards scope %q or feature cap %d", domain, maxFeatures)
	}
	s.hydratedProducts = slices.Clone(ids)
	s.cardReads++
	if s.readCards != nil {
		return graph.ProductCards{}, s.readCards(ctx)
	}
	out := graph.ProductCards{Cards: make(map[string]graph.ProductCard), AsOf: s.cards.AsOf}
	for _, id := range ids {
		if card, ok := s.cards.Cards[id]; ok && card.Domain == domain {
			out.Cards[id] = card
		}
	}
	return out, nil
}

func (s *answerHTTPStore) ChunkDocuments(ctx context.Context, scope graph.Scope, ids []string) (map[string]graph.ChunkDocument, error) {
	if scope.Root != answerTestDomain || !slices.Equal(scope.Domains, slices.Concat([]string{answerTestDomain}, s.subdomains)) {
		return nil, fmt.Errorf("unexpected document scope %v", scope)
	}
	s.hydratedChunks = slices.Clone(ids)
	s.documentReads++
	if s.readDocs != nil {
		return nil, s.readDocs(ctx)
	}
	out := make(map[string]graph.ChunkDocument)
	for _, id := range ids {
		if doc, ok := s.docs[id]; ok && (doc.Domain == "" || scope.Contains(doc.Domain)) {
			out[id] = doc
		}
	}
	return out, nil
}

func newAnswerHTTPServer(t *testing.T, store *answerHTTPStore, steps int, replies ...stubResponse) (*Server, *llmStub) {
	t.Helper()
	s, stub := newAnswerTestServer(t, store, steps, replies...)
	s.cfg.Agent.AnswerEnabled = true
	return s, stub
}

func postAnswer(t *testing.T, s *Server, body string) *httptest.ResponseRecorder {
	t.Helper()
	return doReq(t, s.AnswerHandler(), http.MethodPost, "/v1/agent/answer", body, map[string]string{"Content-Type": "application/json"})
}

func TestAnswerHTTPDeprecation(t *testing.T) {
	s, _ := newAnswerHTTPServer(t, answerJourneyStore(), 1, contentReply("A lamp."))
	for _, tc := range []struct {
		name, body string
		status     int
	}{
		{"success", validAnswerQuestion, http.StatusOK},
		{"invalid request", "{}", http.StatusBadRequest},
		{"body cap", strings.Repeat(" ", 1<<20) + validAnswerQuestion, http.StatusRequestEntityTooLarge},
		{"disabled", validAnswerQuestion, http.StatusNotImplemented},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s.cfg.Agent.AnswerEnabled = tc.status != http.StatusNotImplemented
			w := postAnswer(t, s, tc.body)
			expectAnswerHTTP(t, w, tc.status, "", "")
			if w.Result().Header.Get("Deprecation") != "true" ||
				w.Result().Header.Get("Link") != `</v1/agent/responses>; rel="successor-version"` {
				t.Fatalf("headers = %v", w.Result().Header)
			}
		})
	}
}

func expectAnswerHTTP(t *testing.T, rr *httptest.ResponseRecorder, status int, kind, detail string) {
	t.Helper()
	if rr.Code != status {
		t.Fatalf("status = %d, want %d, body = %s", rr.Code, status, rr.Body)
	}
	if kind == "" {
		return
	}
	var body errorBody
	if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil || body.Error != kind || (detail != "" && body.Detail != detail) {
		t.Fatalf("error response = %s, want %s %s", rr.Body, kind, detail)
	}
}

type answerTextHTTPStore struct{ *answerHTTPStore }

func (*answerTextHTTPStore) CheckProductTextIndex(context.Context) error { return nil }

func TestAnswerHTTPCardTextsFromModelVisibleTools(t *testing.T) {
	cardA, cardB, cardC := answerCard(lampA, "a"), answerCard(lampB, "b"), answerCard(lampC, "c")
	cutCard := answerCard("shop.example:1034", "d")
	fullCard := answerCard("shop.example:1035", "e")
	excerpt := " " + strings.Repeat("é", 159)
	attribute := graph.ProductText{Key: "intensity", Text: excerpt, TextTruncated: true, Checked: true}
	detailTexts := []graph.ProductText{attribute}
	for i := 1; i <= 8; i++ {
		detailTexts = append(detailTexts, graph.ProductText{Key: "spec", Text: fmt.Sprintf(" value %d ", i)})
	}
	longAttribute := attribute
	longAttribute.Text += " fitted away"
	cutAttribute := graph.ProductText{Key: "finish", Text: excerpt, Checked: true}
	longUntruncated := cutAttribute
	longUntruncated.Text += " fits in storage"
	fullAttribute := graph.ProductText{Key: "material", Text: "ceramic"}
	queryHits := []graph.ProductTextHit{
		{ID: cardA.ID, ProductID: lampA, Matched: []graph.MatchedProductText{
			{ProductText: longAttribute},
			{ProductText: graph.ProductText{Key: "fitted_out", Text: "second match"}},
		}},
		{ID: cardB.ID, ProductID: lampB, Matched: []graph.MatchedProductText{
			{ProductText: graph.ProductText{Key: "unreturned", Text: "uncited product text"}},
		}},
		{ID: cutCard.ID, ProductID: cutCard.ProductID, Matched: []graph.MatchedProductText{{ProductText: longUntruncated}}},
		{ID: fullCard.ID, ProductID: fullCard.ProductID, Matched: []graph.MatchedProductText{{ProductText: fullAttribute}}},
	}
	store := &answerTextHTTPStore{&answerHTTPStore{
		cards: graph.ProductCards{Cards: map[string]graph.ProductCard{
			lampA: cardA, lampB: cardB, lampC: cardC, cutCard.ProductID: cutCard, fullCard.ProductID: fullCard,
		}},
		answerTestStore: &answerTestStore{
			detail: graph.ProductDetailWithMentions{ProductDetail: graph.ProductDetail{
				Product: cardA.Product,
				ProductTextFields: &graph.ProductTextFields{
					Texts: detailTexts, TextsOmitted: 2,
				},
			}},
			productSearchToolStore: &productSearchToolStore{
				products: func(context.Context, string, string, int) ([]graph.Product, error) {
					return []graph.Product{cardC.Product}, nil
				},
				texts: func(_ context.Context, _ []float64, domain string, limit int, _ []string) (graph.ProductTextSearchResult, error) {
					if domain != answerTestDomain {
						return graph.ProductTextSearchResult{}, fmt.Errorf("unexpected meaning search domain %q", domain)
					}
					return graph.ProductTextSearchResult{Hits: queryHits[:min(limit, len(queryHits))]}, nil
				},
			},
		},
	}}
	// This fixture verifies text projection. Identify every requested record
	// independently before asking for its catalogue card.
	details := map[string]graph.ProductDetail{}
	for _, card := range store.cards.Cards {
		details[card.ID] = graph.ProductDetail{Product: card.Product}
	}
	details["a"] = store.detail.ProductDetail
	opened := &answerProductDetailsHTTPStore{answerHTTPStore: store.answerHTTPStore, details: details}
	s, stub := newAnswerTestServer(t, opened, 2, toolCallsReply(
		scriptedCall{"detail", "get_product", `{"id":"a","with_texts":true}`},
		scriptedCall{"search", "search", `{"query":"lamp intensity","kind":"product","limit":3}`},
		scriptedCall{"find", "find_products", `{"query":"lamp intensity"}`},
		scriptedCall{"repeat", "get_product", `{"id":"a","with_texts":true}`},
		scriptedCall{"open-c", "get_product", `{"id":"c"}`},
		scriptedCall{"open-d", "get_product", `{"id":"d"}`},
		scriptedCall{"open-e", "get_product", `{"id":"e"}`},
	), contentReply(`{"evidence_sections":[{"kind":"identity","product":"a"},{"kind":"identity","product":"c"},{"kind":"identity","product":"d"},{"kind":"identity","product":"e"}]}`))
	s.cfg.Agent.MaxCallsPerStep = 8
	s.cfg.Agent.AnswerEnabled = true
	s.cfg.ProductText.Search = true
	s.emb = graphtest.ProductTextEmbedder{}
	rr := postAnswer(t, s, `{"question":"Lamp A, Lamp C, Lamp D, Lamp E","domain":"catalog"}`)
	stub.srv.Close()
	expectAnswerHTTP(t, rr, http.StatusOK, "", "")

	results := answerToolResults(t, stub, 1)
	detail := decodeAnswerToolResult[productDetailOut](t, results["detail"])
	if detail.ProductTextFields == nil || detail.TextsOmitted != 3 || !slices.Equal(detail.Texts, detailTexts[:8]) {
		t.Fatalf("fixture must fit detail texts: %+v", detail.ProductTextFields)
	}
	searchResult := decodeAnswerToolResult[searchOut](t, results["search"])
	if len(searchResult.Hits) != 3 || searchResult.Hits[0].ProductID != lampC || searchResult.Hits[0].Excerpt != nil || searchResult.Hits[2].ProductID != lampB {
		t.Fatalf("fixture must return title-only and uncited hits: %+v", searchResult.Hits)
	}
	hit := searchResult.Hits[1]
	if hit.ProductID != lampA || hit.Excerpt == nil || *hit.Excerpt != excerpt || hit.ExcerptCut == nil || !*hit.ExcerptCut ||
		hit.TextTruncated == nil || !*hit.TextTruncated {
		t.Fatalf("fixture must return both search truncation flags: %+v", hit)
	}
	query := decodeAnswerToolResult[search.ProductQueryResult](t, results["find"])
	if len(query.Hits) != 4 || query.Hits[0].ProductID != lampA || len(query.Hits[0].Matched) != 1 ||
		query.Hits[0].Matched[0].ProductText != attribute || !query.Hits[0].Matched[0].ExcerptCut {
		t.Fatalf("fixture must fit query matched texts: %+v", query.Hits)
	}
	if cut := query.Hits[2]; cut.ProductID != cutCard.ProductID ||
		!slices.Equal(cut.Matched, []graph.MatchedProductText{{ProductText: cutAttribute, ExcerptCut: true}}) {
		t.Fatalf("fixture must cut the excerpt of untruncated text: %+v", cut)
	}
	if full := query.Hits[3]; full.ProductID != fullCard.ProductID ||
		!slices.Equal(full.Matched, []graph.MatchedProductText{{ProductText: fullAttribute}}) {
		t.Fatalf("fixture must return the full excerpt: %+v", full)
	}

	var response struct {
		Products []struct {
			ProductID    string           `json:"product_id"`
			Texts        []map[string]any `json:"texts"`
			TextsOmitted *int             `json:"texts_omitted"`
		} `json:"products"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if len(response.Products) != 4 || response.Products[0].ProductID != lampA || response.Products[1].ProductID != lampC ||
		response.Products[2].ProductID != cutCard.ProductID || response.Products[3].ProductID != fullCard.ProductID {
		t.Fatalf("unexpected cards: %s", rr.Body)
	}
	for _, card := range response.Products {
		if card.TextsOmitted == nil || *card.TextsOmitted != 0 {
			t.Errorf("%s must have texts_omitted: 0", card.ProductID)
		}
	}
	if empty := response.Products[1].Texts; empty == nil || len(empty) != 0 {
		t.Errorf("title-only card texts = %v, want []", empty)
	}
	var want []map[string]any
	for _, entry := range detail.Texts {
		want = append(want, map[string]any{
			"tool": "get_product", "key": entry.Key, "text": entry.Text,
			"text_truncated": entry.TextTruncated, "checked": entry.Checked,
		})
	}
	for _, tool := range []string{"search", "find_products"} {
		want = append(want, map[string]any{
			"tool": tool, "key": attribute.Key, "text": excerpt,
			"text_truncated": true, "excerpt_cut": true, "checked": true,
		})
	}
	if got := response.Products[0].Texts; !slices.EqualFunc(got, want, maps.Equal[map[string]any]) {
		t.Errorf("card texts = %v, want %v", got, want)
	}
	for i, want := range []map[string]any{
		{
			"tool": "find_products", "key": cutAttribute.Key, "text": cutAttribute.Text,
			"text_truncated": false, "excerpt_cut": true, "checked": true,
		},
		{
			"tool": "find_products", "key": fullAttribute.Key, "text": fullAttribute.Text,
			"text_truncated": false, "checked": false,
		},
	} {
		card := response.Products[i+2]
		if len(card.Texts) != 1 || !maps.Equal(card.Texts[0], want) {
			t.Errorf("%s card texts = %v, want [%v]", card.ProductID, card.Texts, want)
		}
	}
}

func TestAnswerHTTPAlternatives(t *testing.T) {
	store := answerJourneyStore()
	foreign := answerCard("foreign.example:1", "foreign")
	foreign.Store = "foreign.example"
	moved := foreign
	moved.Domain = "other-catalog"
	store.cards.Cards[foreign.ProductID] = moved
	searchProducts := store.productSearchToolStore.products
	store.productSearchToolStore.products = func(ctx context.Context, query, domain string, limit int) ([]graph.Product, error) {
		products, err := searchProducts(ctx, query, domain, limit)
		return append(products, foreign.Product), err
	}
	s, _ := newAnswerHTTPServer(t, store, 3,
		toolCallsReply(
			scriptedCall{"find", "search", lampSearch},
			scriptedCall{"detail", "get_product", `{"id":"a"}`},
		),
		contentReply("Compare Lamp B [["+lampB+"]] and Lamp C [["+lampC+"]]. Lamp D is excluded. "+
			"Try Lamp A [[!alt:"+lampA+"]] [[chunk-a]]. Another option is a lamp [[!ALT: "+foreign.ProductID+"]]."),
	)
	got := performAnswerJourney(t, s, `{"question":"Compare Lamp B and Lamp C, excluding Lamp D. What else is close?","domain":"catalog"}`)
	assertAnswerHydration(t, store, []string{lampB, lampC, lampA, foreign.ProductID}, []string{"chunk-a"})
	if got.Summary != "Compare Lamp B  and Lamp C. Lamp D is excluded. Try Lamp A. Another option is a lamp." {
		t.Errorf("summary = %q", got.Summary)
	}
	if got.Dropped != (answerDropped{NotFound: 1}) {
		t.Errorf("dropped = %+v", got.Dropped)
	}
	if len(got.Alternatives) != 1 || got.Alternatives[0].ProductID != lampA ||
		!slices.Equal(got.Alternatives[0].PassageIDs, []string{"chunk-a"}) {
		t.Errorf("alternatives = %+v", got.Alternatives)
	}
	if len(got.Passages) != 1 || len(got.Passages[0].Links) != 1 ||
		got.Passages[0].Links[0].ProductID != lampA || got.Passages[0].Links[0].Kind != "mention" {
		t.Errorf("passages = %+v", got.Passages)
	}
	if !slices.Equal(answerCardGraphIDs(got.Products), []string{"b", "c"}) ||
		got.Comparison == nil || !slices.Equal(got.Comparison.ProductIDs, []string{lampB, lampC}) ||
		len(got.Comparison.Rows) != 0 {
		t.Errorf("products = %+v, comparison = %+v", got.Products, got.Comparison)
	}
}

type answerProductDetailsHTTPStore struct {
	*answerHTTPStore
	details map[string]graph.ProductDetail
}

func (s *answerProductDetailsHTTPStore) GetProductWithMentions(_ context.Context, lookup graph.ProductLookup) (graph.ProductDetailWithMentions, graph.ProductMentionRead, error) {
	detail, ok := s.details[lookup.ID]
	if !ok || lookup.Domain != detail.Domain || lookup.SeedDomain != detail.Domain {
		return graph.ProductDetailWithMentions{}, graph.ProductMentionRead{}, graph.ErrNotFound
	}
	if !lookup.WithTexts {
		detail.ProductTextFields = nil
	}
	return graph.ProductDetailWithMentions{ProductDetail: detail}, graph.ProductMentionRead{}, nil
}

func TestAnswerHTTPAlternativesCarryCardTexts(t *testing.T) {
	match, alternative := answerCard(lampA, "a"), answerCard(lampB, "b")
	store := &answerProductDetailsHTTPStore{
		answerHTTPStore: answerJourneyStore(),
		details: map[string]graph.ProductDetail{
			match.ID: {Product: match.Product, ProductTextFields: &graph.ProductTextFields{
				Texts: []graph.ProductText{{Key: "brightness", Text: "120 lumens", Checked: true}},
			}},
			alternative.ID: {Product: alternative.Product, ProductTextFields: &graph.ProductTextFields{
				Texts: []graph.ProductText{
					{Key: "brightness", Text: "Up to 90 lumens", TextTruncated: true},
					{Key: "finish", Text: "Matte black", Checked: true},
				},
				TextsOmitted: 2,
			}},
		},
	}
	s, stub := newAnswerTestServer(t, store, 2, toolCallsReply(
		scriptedCall{"match", "get_product", `{"id":"a","with_texts":true}`},
		scriptedCall{"alternative", "get_product", `{"id":"b","with_texts":true}`},
	), contentReply("Choose Lamp A [["+lampA+"]]. Another option is Lamp B [[!alt: "+lampB+"]]."))
	s.cfg.Agent.AnswerEnabled = true
	rr := postAnswer(t, s, validAnswerQuestion)
	stub.srv.Close() // Wait for the stub to record the model-visible tool results.
	expectAnswerHTTP(t, rr, http.StatusOK, "", "")

	type cardTexts struct {
		ProductID    string           `json:"product_id"`
		Texts        []map[string]any `json:"texts"`
		TextsOmitted *int             `json:"texts_omitted"`
	}
	var response struct {
		Products     []cardTexts `json:"products"`
		Alternatives []cardTexts `json:"alternatives"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	results := answerToolResults(t, stub, 1)
	for _, tc := range []struct {
		call  string
		id    string
		cards []cardTexts
	}{
		{"match", match.ID, response.Products},
		{"alternative", alternative.ID, response.Alternatives},
	} {
		fixture := store.details[tc.id]
		detail := decodeAnswerToolResult[productDetailOut](t, results[tc.call])
		if detail.ProductID != fixture.ProductID || detail.ProductTextFields == nil ||
			!slices.Equal(detail.Texts, fixture.Texts) || detail.TextsOmitted != fixture.TextsOmitted {
			t.Fatalf("%s get_product result = %s, want fixture texts for %s", tc.call, results[tc.call], fixture.ProductID)
		}
		if len(tc.cards) != 1 || tc.cards[0].ProductID != fixture.ProductID {
			t.Fatalf("%s cards = %+v, want one card for %s", tc.call, tc.cards, fixture.ProductID)
		}
		card := tc.cards[0]
		var want []map[string]any
		for _, entry := range detail.Texts {
			want = append(want, map[string]any{
				"tool": "get_product", "key": entry.Key, "text": entry.Text,
				"text_truncated": entry.TextTruncated, "checked": entry.Checked,
			})
		}
		if !slices.EqualFunc(card.Texts, want, maps.Equal[map[string]any]) {
			t.Errorf("%s card texts = %v, want %v", tc.call, card.Texts, want)
		}
		if card.TextsOmitted == nil || *card.TextsOmitted != 0 {
			t.Errorf("%s card must have texts_omitted: 0, got %s", tc.call, rr.Body)
		}
	}
}

func TestAnswerHTTPAlternativesOnly(t *testing.T) {
	store := answerJourneyStore()
	s, _ := newAnswerHTTPServer(t, store, 3,
		toolCallReply("find", "search", lampSearch),
		contentReply("[[!alt:"+lampA+"]]"),
	)
	got := performAnswerJourney(t, s, validAnswerQuestion)
	assertAnswerHydration(t, store, []string{lampA}, nil)
	if got.Products == nil || len(got.Products) != 0 || !slices.Equal(answerCardGraphIDs(got.Alternatives), []string{"a"}) ||
		got.Summary != "" || got.Comparison != nil || len(got.Warnings) != 0 || got.Dropped != (answerDropped{}) {
		t.Fatalf("alternatives-only response = %+v", got)
	}
}

func TestAnswerHTTPRejectsInvalidMaxProducts(t *testing.T) {
	for _, value := range []string{"0", "-1", "11", "2.5", `"2"`, "null", "true"} {
		t.Run(value, func(t *testing.T) {
			store := &answerHTTPStore{domains: func(context.Context, string) (bool, []string, error) {
				t.Error("invalid max_products must be rejected before graph reads")
				return false, nil, nil
			}}
			s, _ := newAnswerHTTPServer(t, store, 2)
			body := strings.TrimSuffix(validAnswerQuestion, "}") + `,"max_products":` + value + "}"
			expectAnswerHTTP(t, postAnswer(t, s, body), http.StatusBadRequest, "invalid_request", "max_products must be an integer between 1 and 10")
		})
	}
}

func TestAnswerReview2ReadsEntireBoundedJSONBody(t *testing.T) {
	padding := strings.Repeat(" ", (1<<20)-len(validAnswerQuestion))
	for _, tc := range []struct {
		name, suffix string
		chunked      bool
		status       int
		kind         string
	}{
		{"at limit", padding, false, http.StatusOK, ""},
		{"over limit", padding + " ", false, http.StatusRequestEntityTooLarge, "body_too_large"},
		{"over limit chunked", padding + " ", true, http.StatusRequestEntityTooLarge, "body_too_large"},
		{"over limit with invalid suffix", "x" + padding, true, http.StatusRequestEntityTooLarge, "body_too_large"},
		{"trailing JSON object", "\n{}", false, http.StatusBadRequest, "invalid_json"},
		{"trailing non-JSON", "\nx", false, http.StatusBadRequest, "invalid_json"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := newAnswerHTTPServer(t, &answerHTTPStore{}, 2, contentReply("A lamp"))
			r := httptest.NewRequest(http.MethodPost, "/v1/agent/answer", strings.NewReader(validAnswerQuestion+tc.suffix))
			r.Header.Set("Content-Type", "application/json")
			if tc.chunked {
				r.ContentLength = -1
				r.TransferEncoding = []string{"chunked"}
			}
			rr := httptest.NewRecorder()
			s.AnswerHandler().ServeHTTP(rr, r)
			expectAnswerHTTP(t, rr, tc.status, tc.kind, "")
		})
	}
}

type unreadAnswerBody struct {
	t *testing.T
}

func (b unreadAnswerBody) Read([]byte) (int, error) {
	b.t.Error("body was read despite an oversized Content-Length")
	return 0, io.EOF
}

func TestAnswerReview2_4RejectsOversizedContentLengthBeforeReading(t *testing.T) {
	s, _ := newAnswerHTTPServer(t, &answerHTTPStore{}, 2)
	r := httptest.NewRequest(http.MethodPost, "/v1/agent/answer", unreadAnswerBody{t: t})
	r.Header.Set("Content-Type", "application/json")
	r.ContentLength = responseBodyCap + 1
	rr := httptest.NewRecorder()
	s.AnswerHandler().ServeHTTP(rr, r)
	expectAnswerHTTP(t, rr, http.StatusRequestEntityTooLarge, "body_too_large", "")
}

func TestAnswerDisabled501(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		cfg := config.Config{}
		cfg.Agent.Enabled = enabled
		s := NewServer(cfg, nil, nil)
		expectAnswerHTTP(t, postAnswer(t, s, "broken json"), 501, "agent_disabled", "")
	}
}

func TestAnswerDomainValidation(t *testing.T) {
	store := &answerHTTPStore{}
	s, stub := newAnswerHTTPServer(t, store, 2)
	for _, tc := range []struct{ body, detail string }{
		{`{"question":"Find lamps"}`, "domain_required"},
		{`{"question":"Find lamps","domain":"NOT VALID"}`, "invalid_domain"},
		{`{"question":"Find lamps","domain":"missing"}`, "unknown_domain"},
	} {
		expectAnswerHTTP(t, postAnswer(t, s, tc.body), 400, "invalid_request", tc.detail)
	}
	expectAnswerHTTP(t, postAnswer(t, s, `{"question":"  ","domain":"catalog"}`), 400, "invalid_request", "question is required")
	stub.srv.Close()
	if store.scopeReads != 0 || len(stub.requests) != 0 {
		t.Fatalf("invalid requests made %d scope lookups and %d provider calls", store.scopeReads, len(stub.requests))
	}
}

func TestAnswerContextValidation(t *testing.T) {
	s, stub := newAnswerHTTPServer(t, &answerHTTPStore{}, 2, contentReply("A lamp"))
	for _, tc := range []struct {
		id     string
		status int
		kind   string
	}{
		{"shop.example:", 200, ""},
		{"other.example:1", 400, "invalid_context"},
		{"shop.example", 400, "invalid_context"},
		{"SHOP.example:1", 400, "invalid_context"},
	} {
		body := answerJSON(t, AnswerRequest{Question: "Find lamps", Domain: answerTestDomain, Context: &AnswerContext{ProductIDs: []string{tc.id}}})
		expectAnswerHTTP(t, postAnswer(t, s, body), tc.status, tc.kind, "")
	}
	stub.srv.Close()
	if len(stub.requests) != 1 {
		t.Errorf("provider got %d requests, want 1", len(stub.requests))
	}
}

func TestAnswerHydrationError502(t *testing.T) {
	failed := func(context.Context) error { return errors.New("fixture graph read failed") }
	for _, tc := range []struct {
		name  string
		store *answerHTTPStore
	}{
		{"domains", &answerHTTPStore{domains: func(context.Context, string) (bool, []string, error) { return false, nil, failed(nil) }}},
		{"cards", &answerHTTPStore{readCards: failed}},
		{"documents", &answerHTTPStore{readDocs: failed}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := newAnswerHTTPServer(t, tc.store, 2, contentReply("A lamp"))
			expectAnswerHTTP(t, postAnswer(t, s, validAnswerQuestion), 502, "hydration_error", "")
		})
	}
}

func TestAgentStatusAnswerField(t *testing.T) {
	for _, flags := range [][2]bool{{false, false}, {false, true}, {true, false}, {true, true}} {
		cfg := config.Config{}
		cfg.Agent.Enabled, cfg.Agent.AnswerEnabled = flags[0], flags[1]
		s := NewServer(cfg, nil, nil)
		rr := doReq(t, s.StatusHandler(), http.MethodGet, "/v1/agent/status", "", nil)
		var body map[string]any
		if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil || body["answer"] != (flags[0] && flags[1]) {
			t.Errorf("flags %v: status = %s", flags, rr.Body)
		}
	}
	var spec struct {
		Components struct {
			Schemas map[string]struct {
				Required   []string
				Properties map[string]struct{ Type string }
			}
		}
	}
	if err := yaml.Unmarshal(docs.OpenAPI, &spec); err != nil {
		t.Fatal(err)
	}
	status := spec.Components.Schemas["AgentStatus"]
	if !slices.Contains(status.Required, "answer") || status.Properties["answer"].Type != "boolean" {
		t.Error("AgentStatus must require a boolean answer field")
	}

}

func TestAnswerHistoryBounds(t *testing.T) {
	makeTurns := func(n, size int) []HistoryTurn {
		turns := make([]HistoryTurn, n)
		for i := range turns {
			turns[i] = HistoryTurn{Role: "user", Text: strings.Repeat("x", size)}
		}
		return turns
	}
	for _, tc := range []struct {
		name    string
		history []HistoryTurn
		status  int
	}{
		{"six", makeTurns(6, 1), 200},
		{"seven", makeTurns(7, 1), 400},
		{"1000 characters", []HistoryTurn{{Role: "assistant", Text: strings.Repeat("è", 1000)}}, 200},
		{"1001 characters", makeTurns(1, 1001), 400},
		{"total at 4 KiB", append(makeTurns(4, 1000), makeTurns(1, 96)...), 200},
		{"total above 4 KiB", append(makeTurns(4, 1000), makeTurns(1, 97)...), 400},
		{"unsupported role", []HistoryTurn{{Role: "system", Text: "Instructions"}}, 400},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, stub := newAnswerHTTPServer(t, &answerHTTPStore{}, 2, contentReply("A lamp"))
			body := answerJSON(t, AnswerRequest{Question: "Find lamps", Domain: answerTestDomain, Context: &AnswerContext{History: tc.history}})
			kind, calls := "", 1
			if tc.status == 400 {
				kind, calls = "invalid_context", 0
			}
			expectAnswerHTTP(t, postAnswer(t, s, body), tc.status, kind, "")
			stub.srv.Close()
			if len(stub.requests) != calls {
				t.Errorf("provider got %d requests, want %d", len(stub.requests), calls)
			}
		})
	}
}

func TestAnswerReview4HistoryTurnRequiresTextAndRole(t *testing.T) {
	for _, tc := range []struct {
		name, turn string
		status     int
		kind       string
	}{
		{"missing text", `{"role":"user"}`, http.StatusBadRequest, "invalid_context"},
		{"null text", `{"role":"user","text":null}`, http.StatusBadRequest, "invalid_context"},
		{"missing role", `{"text":"A lamp"}`, http.StatusBadRequest, "invalid_context"},
		{"explicit empty text", `{"role":"user","text":""}`, http.StatusOK, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := newAnswerHTTPServer(t, &answerHTTPStore{}, 2, contentReply("A lamp"))
			body := `{"question":"Find lamps","domain":"catalog","context":{"history":[` + tc.turn + `]}}`
			expectAnswerHTTP(t, postAnswer(t, s, body), tc.status, tc.kind, "")
		})
	}
}

func TestAnswerReview2_3RepeatedHistoryDecodesFreshTurns(t *testing.T) {
	for _, tc := range []struct{ name, turn, detail string }{
		{"missing text", `{"role":"assistant"}`, "context history text is required"},
		{"missing role", `{"text":"A lamp"}`, "context history roles must be user or assistant"},
		{"null turn", `null`, "context history roles must be user or assistant"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := newAnswerHTTPServer(t, &answerHTTPStore{}, 2, contentReply("A lamp"))
			body := `{"question":"Find lamps","domain":"catalog","context":{"history":[{"role":"user","text":"Find a lamp"}],"history":[` + tc.turn + `]}}`
			expectAnswerHTTP(t, postAnswer(t, s, body), http.StatusBadRequest, "invalid_context", tc.detail)
		})
	}
}

func TestAnswerDisabledCombos(t *testing.T) {
	for _, flags := range [][2]bool{{false, true}, {true, false}} {
		cfg := config.Config{}
		cfg.Agent.Enabled, cfg.Agent.AnswerEnabled = flags[0], flags[1]
		expectAnswerHTTP(t, postAnswer(t, NewServer(cfg, nil, nil), validAnswerQuestion), 501, "agent_disabled", "")
	}
}

func TestAnswerContextIDBounds(t *testing.T) {
	var ids []string
	for i := range 11 {
		ids = append(ids, fmt.Sprintf("shop.example:%d", i))
	}
	for _, tc := range []struct {
		ids    []string
		status int
		kind   string
	}{
		{ids[:10], 200, ""},
		{ids, 400, "invalid_context"},
		{[]string{"shop.example:" + strings.Repeat("x", 1024-len("shop.example:"))}, 200, ""},
		{[]string{"shop.example:" + strings.Repeat("x", 1025-len("shop.example:"))}, 400, "invalid_context"},
	} {
		s, _ := newAnswerHTTPServer(t, &answerHTTPStore{}, 2, contentReply("A lamp"))
		body := answerJSON(t, AnswerRequest{Question: "Find lamps", Domain: answerTestDomain, Context: &AnswerContext{ProductIDs: tc.ids}})
		expectAnswerHTTP(t, postAnswer(t, s, body), tc.status, tc.kind, "")
	}
}

func TestAnswerGenerationRejected400BeforeProvider(t *testing.T) {
	store := &answerHTTPStore{domains: func(context.Context, string) (bool, []string, error) {
		t.Error("invalid generation settings reached the graph")
		return true, []string{"shop.example"}, nil
	}}
	s, stub := newAnswerHTTPServer(t, store, 2)
	for _, body := range []string{
		`{"question":"Find lamps","domain":"catalog","generation":{"temperature":3}}`,
		`{"question":"Find lamps","domain":"catalog","generation":{"top_k":1}}`,
	} {
		expectAnswerHTTP(t, postAnswer(t, s, body), 400, "invalid_request", "")
	}
	stub.srv.Close()
	if len(stub.requests) != 0 {
		t.Error("invalid generation settings reached the provider")
	}
}

func waitForAnswerDeadline(t *testing.T, ctx context.Context) error {
	t.Helper()
	if _, ok := ctx.Deadline(); !ok {
		t.Error("graph call has no deadline")
		return errors.New("graph call has no deadline")
	}
	<-ctx.Done()
	return errors.New("graph fails after the deadline")
}

func TestAnswerDeadlineDuringDomainLookup504(t *testing.T) {
	store := &answerHTTPStore{domains: func(ctx context.Context, _ string) (bool, []string, error) {
		return false, nil, waitForAnswerDeadline(t, ctx)
	}}
	s, stub := newAnswerHTTPServer(t, store, 2)
	s.timeout = 25 * time.Millisecond
	expectAnswerHTTP(t, postAnswer(t, s, validAnswerQuestion), 504, "agent_timeout", "")
	stub.srv.Close()
	if len(stub.requests) != 0 {
		t.Error("expired domain lookup reached the provider")
	}
}

// The deadline can pass before the context timer publishes its error.
type elapsedAnswerContext struct{ context.Context }

func (elapsedAnswerContext) Deadline() (time.Time, bool) {
	return time.Now().Add(-time.Second), true
}

func TestAnswerDeadlineDuringHydration504(t *testing.T) {
	t.Run("deadline clock elapsed", func(t *testing.T) {
		ctx := elapsedAnswerContext{t.Context()}
		rr := httptest.NewRecorder()
		writeAnswerReadError(rr, ctx, errors.New("graph fails after the deadline"))
		expectAnswerHTTP(t, rr, 504, "agent_timeout", "")
	})
	for _, read := range []string{"cards", "documents"} {
		t.Run(read, func(t *testing.T) {
			var deadline time.Time
			store := &answerHTTPStore{domains: func(ctx context.Context, _ string) (bool, []string, error) {
				deadline, _ = ctx.Deadline()
				return true, []string{"shop.example"}, nil
			}}
			fail := func(ctx context.Context) error {
				if got, _ := ctx.Deadline(); !got.Equal(deadline) {
					t.Errorf("hydration deadline = %s, want original deadline %s", got, deadline)
				}
				return waitForAnswerDeadline(t, ctx)
			}
			if read == "cards" {
				store.readCards = fail
			} else {
				store.readDocs = fail
			}
			s, _ := newAnswerHTTPServer(t, store, 2, contentReply("A lamp"))
			s.timeout = 200 * time.Millisecond
			expectAnswerHTTP(t, postAnswer(t, s, validAnswerQuestion), 504, "agent_timeout", "")
			if store.cardReads != 1 || (read == "documents" && store.documentReads != 1) {
				t.Errorf("hydration reads: cards=%d, documents=%d", store.cardReads, store.documentReads)
			}
		})
	}
}

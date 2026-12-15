package agent

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/alessiosavi/go-knowledge-graph/internal/config"
	"github.com/alessiosavi/go-knowledge-graph/internal/graph"
	"github.com/alessiosavi/go-knowledge-graph/internal/vocabulary"
)

var termTestScope = Scope{Domain: "fixture-domain", Store: "fixture.invalid"}

const termTestCurrent = "sample term select alpha"

type termReadSpy struct {
	passages              map[string]vocabulary.Passage
	superseded            map[string]bool
	record                string
	flags                 SearchFlags
	hits                  []Hit
	products              map[string]TermProduct
	calls                 []string
	query                 string
	searchErr, passageErr error
	onRead                func(context.Context)
	onSearch              func()
}

func (s *termReadSpy) Passage(_ context.Context, scope Scope, id string) (vocabulary.Passage, error) {
	s.calls = append(s.calls, "passage:"+id)
	if s.passageErr != nil {
		return vocabulary.Passage{}, s.passageErr
	}
	p, ok := s.passages[id]
	if !ok || s.superseded[id] || scope != termTestScope {
		return vocabulary.Passage{}, vocabulary.ErrPassageNotFound
	}
	return p, nil
}

func (s *termReadSpy) RecordText(_ context.Context, scope Scope, id, key string) (string, bool, error) {
	s.calls = append(s.calls, "record:"+id+":"+key)
	return s.record, scope == termTestScope && s.record != "", nil
}

func (s *termReadSpy) DomainStores(context.Context, string) (bool, []string, error) {
	return true, []string{termTestScope.Store}, nil
}

func (s *termReadSpy) SearchProducts(_ context.Context, scope Scope, query string, limit int) ([]Hit, SearchFlags, error) {
	s.calls = append(s.calls, "search")
	s.query = query
	if scope != termTestScope || limit != 10 {
		return nil, SearchFlags{}, errors.New("unexpected search scope or limit")
	}
	if s.onSearch != nil {
		s.onSearch()
	}
	return s.hits, s.flags, s.searchErr
}

func (s *termReadSpy) ReadProduct(ctx context.Context, scope Scope, id string) (TermProduct, error) {
	s.calls = append(s.calls, "product:"+id)
	if s.onRead != nil {
		s.onRead(ctx)
	}
	p, ok := s.products[id]
	if !ok || scope != termTestScope {
		return TermProduct{}, graph.ErrNotFound
	}
	return p, nil
}

func termFixture() (*termReadSpy, vocabulary.Vocabulary) {
	s := &termReadSpy{
		passages: make(map[string]vocabulary.Passage), record: "approved value",
		products: make(map[string]TermProduct),
	}
	term := vocabulary.Term{ID: "sample", Phrases: []string{"sample term"}}
	for i, name := range []string{"alpha", "beta"} {
		id := strings.Repeat("a", 32) + fmt.Sprintf("-c%d", i)
		raw := []byte(" source evidence for " + name + "\n")
		p := vocabulary.Passage{ID: id, Text: raw, SHA256: fmt.Sprintf("%x", sha256.Sum256(raw))}
		s.passages[id] = p
		term.Readings = append(term.Readings, vocabulary.Reading{
			ID: name, Label: name, PickPhrases: []string{"select " + name},
			ProductQuery: "catalogue " + name, ProductTypeAny: []string{"fixture widget"}, RequireAny: []string{"m:7"},
			Passages: []vocabulary.PassageRef{{ID: id, SHA256: p.SHA256}},
		})
	}
	term.Readings[1].Records = []vocabulary.RecordCheck{{
		ProductID: termTestScope.Store + ":fixture", TextKey: "sample", TextValue: s.record,
	}}
	return s, vocabulary.Vocabulary{Domain: termTestScope.Domain, Version: 2, Terms: []vocabulary.Term{term}}
}

func prepareTermFixture(t *testing.T, spy *termReadSpy, v vocabulary.Vocabulary) vocabulary.Active {
	t.Helper()
	active, status := vocabulary.Prepare(t.Context(), v, "example", spy, spy)
	if status.State != "on" {
		t.Fatalf("startup = %+v", status)
	}
	spy.calls = nil
	return active
}

func TestTermEvidenceRecheckedAtUse(t *testing.T) {
	for _, tc := range []struct {
		name, reason string
		mutate       func(*termReadSpy, *vocabulary.Vocabulary, *Scope)
	}{
		{"same_id_changed_bytes", "vocabulary_evidence_missing", func(s *termReadSpy, v *vocabulary.Vocabulary, _ *Scope) {
			id := v.Terms[0].Readings[0].Passages[0].ID
			p := s.passages[id]
			p.Text = []byte("changed source evidence")
			s.passages[id] = p
		}},
		{"missing_sibling", "vocabulary_evidence_missing", func(s *termReadSpy, v *vocabulary.Vocabulary, _ *Scope) {
			delete(s.passages, v.Terms[0].Readings[1].Passages[0].ID)
		}},
		{"outside_scope", "vocabulary_evidence_missing", func(_ *termReadSpy, _ *vocabulary.Vocabulary, scope *Scope) {
			scope.Domain = "second-fixture"
		}},
		{"oversized_passage", "term_evidence_too_large", func(s *termReadSpy, v *vocabulary.Vocabulary, _ *Scope) {
			ref := &v.Terms[0].Readings[0].Passages[0]
			p := s.passages[ref.ID]
			p.Text = []byte(strings.Repeat("é", 1501))
			p.SHA256 = fmt.Sprintf("%x", sha256.Sum256(p.Text))
			ref.SHA256 = p.SHA256
			s.passages[ref.ID] = p
		}},
		{"changed_sibling_record", "vocabulary_evidence_missing", func(s *termReadSpy, _ *vocabulary.Vocabulary, _ *Scope) {
			s.record = "changed value"
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spy, v := termFixture()
			active := prepareTermFixture(t, spy, v)
			scope := active.Scope
			tc.mutate(spy, &v, &scope)
			e, outcome, err := ReadTerm(t.Context(), spy, scope, active.Match(termTestCurrent, nil), termTestCurrent, time.Second)
			if err != nil || outcome != vocabulary.None || e.Reason != tc.reason || len(e.Passages) != 0 || len(e.Eligible) != 0 || slices.Contains(spy.calls, "search") {
				t.Fatalf("evidence=%+v outcome=%q err=%v calls=%v", e, outcome, err, spy.calls)
			}
		})
	}
}

func TestTermAskReturnsVerifiedBytesOnly(t *testing.T) {
	spy, v := termFixture()
	active := prepareTermFixture(t, spy, v)
	const current = "sample term"
	e, outcome, err := ReadTerm(t.Context(), spy, active.Scope, active.Match(current, nil), current, time.Second)
	if err != nil || outcome != vocabulary.Ask || len(e.Passages) != 2 || len(e.Eligible) != 0 || e.Query != "" || len(spy.calls) != 3 {
		t.Fatalf("evidence=%+v outcome=%q err=%v calls=%v", e, outcome, err, spy.calls)
	}
	for i, p := range e.Passages {
		ref := v.Terms[0].Readings[i].Passages[0]
		want := spy.passages[ref.ID]
		if p.ID != want.ID || p.SHA256 != want.SHA256 || string(p.Text) != string(want.Text) {
			t.Fatalf("passage=%+v want=%+v", p, want)
		}
	}
}

func TestTermR1BoundsAndFitFlags(t *testing.T) {
	for _, tc := range []struct {
		name, current, query string
		history              []vocabulary.Turn
		want                 Outcome
	}{
		{"current", termTestCurrent, termTestCurrent + " catalogue alpha", nil, vocabulary.Resolved},
		{"history", "sample term", "catalogue alpha", []vocabulary.Turn{{Role: "user", Text: "sample term"}, {Role: "user", Text: "select alpha"}}, TermNoProduct},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spy, v := termFixture()
			active := prepareTermFixture(t, spy, v)
			spy.flags = SearchFlags{HitsOmitted: 2, MeaningPartial: true, MeaningTruncated: true}
			for i := 0; i < 13; i++ {
				id := fmt.Sprintf("product-%02d", i)
				spy.hits = append(spy.hits, Hit{ID: id})
				if i == 0 {
					spy.hits = append(spy.hits, Hit{ID: id})
				}
				p := TermProduct{CanonicalID: id, Record: vocabulary.ProductRecord{Category: "fixture widget", FeatureValues: make([]string, 46)}, Payload: json.RawMessage(`{"id":"fixture"}`)}
				if tc.want == vocabulary.Resolved {
					p.Record.FeatureValues[45] = "m:7 with case"
				}
				spy.products[id] = p
			}
			e, outcome, err := ReadTerm(t.Context(), spy, active.Scope, active.Match(tc.current, tc.history), tc.current, time.Second)
			if err != nil || outcome != tc.want || e.Query != tc.query || spy.query != tc.query || len(e.HitIDs) != 10 || len(e.Passages) != 1 {
				t.Fatalf("evidence=%+v outcome=%q err=%v calls=%v", e, outcome, err, spy.calls)
			}
			if !slices.Equal(spy.calls[4:], termProductCalls(e.HitIDs)) {
				t.Fatalf("record reads = %v, hit ids = %v", spy.calls, e.HitIDs)
			}
			if outcome == vocabulary.Resolved && (len(e.Eligible) != 5 || !slices.Equal(e.EligibleIDs, e.HitIDs[:5])) {
				t.Fatalf("eligible=%v, hits=%v", e.EligibleIDs, e.HitIDs)
			}
		})
	}
}

func termProductCalls(ids []string) []string {
	calls := make([]string, len(ids))
	for i, id := range ids {
		calls[i] = "product:" + id
	}
	return calls
}

func TestTermRetrievalFailures(t *testing.T) {
	for _, tc := range []struct {
		name      string
		setup     func(*termReadSpy)
		budget    time.Duration
		wantCalls int
		wantErr   error
	}{
		{"zero_budget", func(*termReadSpy) {}, 0, 0, nil},
		{"negative_budget", func(*termReadSpy) {}, -time.Second, 0, nil},
		{"passage_timeout", func(s *termReadSpy) { s.passageErr = context.DeadlineExceeded }, time.Second, 1, context.DeadlineExceeded},
		{"search_error", func(s *termReadSpy) { s.searchErr = graph.ErrNotFound }, time.Second, 4, graph.ErrNotFound},
		{"products_error", func(s *termReadSpy) { s.flags.ProductsError = "unavailable" }, time.Second, 4, nil},
		{"meaning_error", func(s *termReadSpy) { s.flags.MeaningError = "timeout" }, time.Second, 4, nil},
		{"missing_product", func(s *termReadSpy) { delete(s.products, "one") }, time.Second, 5, graph.ErrNotFound},
		{"blocked_product", func(s *termReadSpy) { s.onRead = func(ctx context.Context) { <-ctx.Done() } }, 100 * time.Millisecond, 5, context.DeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spy, v := termFixture()
			active := prepareTermFixture(t, spy, v)
			spy.hits = []Hit{{ID: "one"}, {ID: "two"}}
			spy.products["one"] = TermProduct{CanonicalID: "one"}
			tc.setup(spy)
			e, outcome, err := ReadTerm(t.Context(), spy, active.Scope, active.Match(termTestCurrent, nil), termTestCurrent, tc.budget)
			if outcome != TermRetrievalFailed || len(e.Passages) != 0 || len(e.Eligible) != 0 || len(spy.calls) != tc.wantCalls {
				t.Fatalf("evidence=%+v outcome=%q err=%v calls=%v", e, outcome, err, spy.calls)
			}
			if tc.wantErr != nil && !errors.Is(err, tc.wantErr) {
				t.Fatalf("err = %v, want %v", err, tc.wantErr)
			}
		})
	}
	t.Run("parent_cancel", func(t *testing.T) {
		spy, v := termFixture()
		active := prepareTermFixture(t, spy, v)
		ctx, cancel := context.WithCancel(t.Context())
		spy.onSearch = cancel
		e, _, err := ReadTerm(ctx, spy, active.Scope, active.Match(termTestCurrent, nil), termTestCurrent, time.Second)
		if err != context.Canceled || len(spy.calls) != 4 || len(e.Passages) != 0 {
			t.Fatalf("evidence=%+v err=%v calls=%v", e, err, spy.calls)
		}
	})
}

func TestTermPreviewReadOnlyAndMissingDocuments(t *testing.T) {
	spy, v := termFixture()
	reading := &v.Terms[0].Readings[0]
	ref := &reading.Passages[0]
	p := spy.passages[ref.ID]
	p.Text = []byte(strings.Repeat("é", 720))
	p.SHA256 = fmt.Sprintf("%x", sha256.Sum256(p.Text))
	ref.SHA256 = p.SHA256
	spy.passages[ref.ID] = p
	// Report a changed chunk, a superseded document and a hard-deleted document
	// without applying any updates to their evidence references.
	reading.Passages = append(reading.Passages, vocabulary.PassageRef{ID: strings.Repeat("b", 32) + "-c0", SHA256: p.SHA256})
	spy.passages[reading.Passages[1].ID] = vocabulary.Passage{ID: reading.Passages[1].ID, Text: []byte("replacement")}
	sibling := &v.Terms[0].Readings[1]
	superseded := sibling.Passages[0].ID
	spy.superseded = map[string]bool{superseded: true}
	deleted := strings.Repeat("c", 32) + "-c0"
	sibling.Passages = append(sibling.Passages, vocabulary.PassageRef{ID: deleted, SHA256: p.SHA256})
	spy.hits = []Hit{{ID: "yes"}, {ID: "wrong-type"}, {ID: "wrong-token"}}
	spy.products["yes"] = TermProduct{CanonicalID: "yes", Record: vocabulary.ProductRecord{Title: "fixture widget m:7"}}
	spy.products["wrong-type"] = TermProduct{CanonicalID: "wrong-type", Record: vocabulary.ProductRecord{Title: "fixture gadget m:7"}}
	spy.products["wrong-token"] = TermProduct{CanonicalID: "wrong-token", Record: vocabulary.ProductRecord{Title: "fixture widget m:70"}}
	report, err := Preview(t.Context(), spy, termTestScope, v)
	wantCalls := []string{
		"passage:" + reading.Passages[0].ID, "passage:" + reading.Passages[1].ID, "search",
		"product:yes", "product:wrong-type", "product:wrong-token",
		"passage:" + superseded, "passage:" + deleted, "record:" + sibling.Records[0].ProductID + ":sample", "search",
		"product:yes", "product:wrong-type", "product:wrong-token",
	}
	if err != nil || len(report.Readings) != 2 || !slices.Equal(spy.calls, wantCalls) {
		t.Fatalf("report=%+v err=%v store calls=%v", report, err, spy.calls)
	}
	alpha, beta := report.Readings[0], report.Readings[1]
	if alpha.Query != reading.ProductQuery || len(alpha.Passages) != 2 || alpha.Passages[0].Status != "verified" ||
		utf8.RuneCountInString(alpha.Passages[0].Excerpt) != 600 || alpha.Passages[1].Status != "stale_passage" ||
		len(beta.Passages) != 2 || beta.Passages[0].Status != "missing_passage" ||
		beta.Passages[1].Status != "missing_passage" || len(beta.Records) != 1 || !beta.Records[0].Matches {
		t.Fatalf("passages/records: alpha=%+v beta=%+v", alpha, beta)
	}
	want := []PreviewHit{{CanonicalID: "yes", Eligible: true}, {CanonicalID: "wrong-type", FailingRule: "product_type_any"}, {CanonicalID: "wrong-token", FailingRule: "require_any"}}
	if !slices.Equal(alpha.Hits, want) {
		t.Fatalf("hits=%+v want=%+v", alpha.Hits, want)
	}
}

type termAdapterStore struct {
	productSearchToolStore
	scope        Scope
	bindings     []string
	detail       graph.ProductDetail
	productReads int
	beforeRead   func()
}

func (s *termAdapterStore) DomainStores(_ context.Context, domain string) (bool, []string, error) {
	return domain == s.scope.Domain, s.bindings, nil
}

func (s *termAdapterStore) GetVocabularyProduct(_ context.Context, scope Scope, id string) (graph.ProductDetail, error) {
	s.productReads++
	if s.beforeRead != nil {
		s.beforeRead()
	}
	if scope != s.scope || id != s.detail.ID {
		return graph.ProductDetail{}, graph.ErrNotFound
	}
	return s.detail, nil
}

func (s *termAdapterStore) GetProduct(_ context.Context, _ graph.ProductLookup) (graph.ProductDetail, error) {
	return s.detail, nil
}

func TestTermAdapterMeaningAndSingleProductSnapshot(t *testing.T) {
	spy, v := termFixture()
	active := prepareTermFixture(t, spy, v)
	store := &termAdapterStore{scope: active.Scope, bindings: []string{active.Scope.Store}}
	prod := graph.Product{ID: "new-release", Store: active.Scope.Store, Domain: active.Scope.Domain, Title: "Fixture widget", ProductID: active.Scope.Store + ":fixture"}
	store.products = func(context.Context, string, string, int) ([]graph.Product, error) { return nil, nil }
	store.texts = func(_ context.Context, _ []float64, domain string, _ int, _ []string) (graph.ProductTextSearchResult, error) {
		if domain != active.Scope.Domain {
			t.Fatalf("meaning search domain = %q", domain)
		}
		return graph.ProductTextSearchResult{Hits: []graph.ProductTextHit{{
			ID: prod.ID, Store: prod.Store, ProductID: prod.ProductID, Domain: prod.Domain, Title: prod.Title,
			Matched: []graph.MatchedProductText{{ProductText: graph.ProductText{Text: "meaning fixture"}}},
		}}}, nil
	}
	server := &Server{store: store, cfg: config.Config{ProductText: config.ProductTextConfig{Search: true}}, emb: &meaningSearchEmbedder{}}
	reader := termGraphReader{server: server, store: store, EvidenceChecker: spy}
	hits, _, err := reader.SearchProducts(t.Context(), active.Scope, "fixture query", 10)
	if err != nil || !slices.Equal(hits, []Hit{{ID: prod.ID}}) || !store.textSearchCalled.Load() {
		t.Fatalf("hits=%v meaningCalled=%t err=%v", hits, store.textSearchCalled.Load(), err)
	}

	// Model a release change between search and the product read. Eligibility
	// depends on a tail feature that is absent from the model's bounded payload.
	after := graph.ProductDetail{Product: prod, Features: make([]graph.ProductEvidence, 46),
		ProductTextFields: &graph.ProductTextFields{Texts: []graph.ProductText{{Key: "fixture", Text: "new snapshot"}}}}
	for i := range after.Features {
		after.Features[i] = graph.ProductEvidence{Raw: strings.Repeat("x", 950), ReleaseID: "new"}
	}
	after.Features[45].Raw = "m:7"
	store.detail = graph.ProductDetail{Product: prod, Features: []graph.ProductEvidence{{Raw: "different value", ReleaseID: "old"}}}
	store.beforeRead = func() { store.detail = after }
	e, outcome, err := ReadTerm(t.Context(), reader, active.Scope, active.Match(termTestCurrent, nil), termTestCurrent, time.Second)
	if err != nil || outcome != vocabulary.Resolved || len(e.Eligible) != 1 || store.productReads != 1 {
		t.Fatalf("outcome=%q eligible=%d reads=%d err=%v", outcome, len(e.Eligible), store.productReads, err)
	}
	payload := e.Eligible[0].Payload
	wire, err := server.toolGetProduct(withScope(t.Context(), graph.Exact(active.Scope.Domain)), json.RawMessage(`{"id":"new-release","with_texts":true,"with_mentions":false}`))
	if err != nil {
		t.Fatal(err)
	}
	want, err := json.Marshal(wire)
	if err != nil || string(payload) != string(want) || strings.Contains(string(payload), "m:7") || !strings.Contains(string(payload), "new snapshot") {
		t.Fatalf("payload size=%d want %d, contains tail=%t contains new texts=%t, err=%v",
			len(payload), len(want), strings.Contains(string(payload), "m:7"), strings.Contains(string(payload), "new snapshot"), err)
	}
}

func TestTermAdapterRejectsOtherBindingsAndHits(t *testing.T) {
	spy, _ := termFixture()
	store := &termAdapterStore{scope: termTestScope, bindings: []string{termTestScope.Store, "other.invalid"}}
	searches := 0
	store.products = func(context.Context, string, string, int) ([]graph.Product, error) {
		searches++
		return []graph.Product{
			{ID: "outside-domain", Domain: "other-fixture", Store: termTestScope.Store},
			{ID: "outside-store", Domain: termTestScope.Domain, Store: "other.invalid"},
			{ID: "inside", Domain: termTestScope.Domain, Store: termTestScope.Store},
		}, nil
	}
	reader := termGraphReader{server: &Server{store: store}, store: store, EvidenceChecker: spy}
	if hits, _, err := reader.SearchProducts(t.Context(), termTestScope, "fixture query", 10); len(hits) != 0 ||
		!errors.Is(err, vocabulary.ErrScopeUnavailable) || searches != 0 {
		t.Fatalf("multi-store search: hits=%v calls=%d err=%v", hits, searches, err)
	}
	store.bindings = []string{termTestScope.Store}
	if hits, _, err := reader.SearchProducts(t.Context(), termTestScope, "fixture query", 10); err != nil ||
		!slices.Equal(hits, []Hit{{ID: "inside"}}) || searches != 1 {
		t.Fatalf("scoped search: hits=%v calls=%d err=%v", hits, searches, err)
	}
}

package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/alessiosavi/go-knowledge-graph/internal/conversation"
	"github.com/alessiosavi/go-knowledge-graph/internal/eventdate"
	"github.com/alessiosavi/go-knowledge-graph/internal/graph"
	"github.com/alessiosavi/go-knowledge-graph/internal/graph/graphtest"
)

type eventJourneyStore struct {
	*answerProductDetailsHTTPStore
	records         map[string]graph.EventProduct
	reads           [][]string
	readErr         error
	beforeEventRead func(context.Context, []string) error
}

func (s *eventJourneyStore) EventProducts(ctx context.Context, ids []string) (map[string]graph.EventProduct, error) {
	s.reads = append(s.reads, slices.Clone(ids))
	if s.beforeEventRead != nil {
		if err := s.beforeEventRead(ctx, ids); err != nil {
			return nil, err
		}
	}
	out := make(map[string]graph.EventProduct)
	for _, id := range ids {
		if record, ok := s.records[id]; ok {
			out[id] = record
		}
	}
	return out, s.readErr
}

func (s *eventJourneyStore) GetProductWithMentions(ctx context.Context, lookup graph.ProductLookup) (graph.ProductDetailWithMentions, graph.ProductMentionRead, error) {
	detail, read, err := s.answerProductDetailsHTTPStore.GetProductWithMentions(ctx, lookup)
	if err == nil && detail.ProductTextFields != nil && len(lookup.TextKeys) != 0 {
		fields := *detail.ProductTextFields
		fields.Texts = slices.DeleteFunc(slices.Clone(fields.Texts), func(text graph.ProductText) bool {
			return !slices.Contains(lookup.TextKeys, text.Key)
		})
		detail.ProductTextFields = &fields
	}
	return detail, read, err
}

func newEventJourneyStore() *eventJourneyStore {
	s := &eventJourneyStore{answerProductDetailsHTTPStore: answerJourneyProductDetailsStore(), records: make(map[string]graph.EventProduct)}
	s.products = func(context.Context, string, string, int) ([]graph.Product, error) { return nil, nil }
	for i, productID := range []string{lampA, lampB, lampC, "shop.example:1004"} {
		id := string(rune('a' + i))
		card := answerCard(productID, id)
		card.Title = "Fixture course"
		card.Category = "Training courses"
		s.cards.Cards[productID] = card
		s.details[id] = graph.ProductDetail{Product: card.Product}
		s.records[id] = graph.EventProduct{Title: card.Title}
	}
	return s
}

func setEventText(s *eventJourneyStore, id, text string) {
	record := s.records[id]
	record.Texts = []eventdate.Text{{Key: "event_date", Text: text}}
	s.records[id] = record
}

func eventRunDate(day int) time.Time {
	return time.Date(2026, time.April, day, 0, 0, 0, 0, time.UTC)
}

func TestEventProductTool(t *testing.T) {
	store := newEventJourneyStore()
	detail := store.details["a"]
	detail.ProductTextFields = &graph.ProductTextFields{}
	record := store.records["a"]
	for i := range 8 {
		key := fmt.Sprintf("description_%d", i)
		value := strings.Repeat("<", 2048)
		detail.Texts = append(detail.Texts, graph.ProductText{Key: key, Text: value})
		record.Texts = append(record.Texts, eventdate.Text{Key: key, Text: value})
	}
	detail.Texts = append(detail.Texts, graph.ProductText{Key: "event_date", Text: "17 April 2026"})
	record.Texts = append(record.Texts, eventdate.Text{Key: "event_date", Text: "17 April 2026"})
	store.details["a"], store.records["a"] = detail, record
	ordinary := store.details["b"]
	ordinary.Category = "Golf course accessories"
	ordinary.ProductTextFields = &graph.ProductTextFields{Texts: []graph.ProductText{{Key: "expiry", Text: "24 April 2026"}}}
	store.details["b"] = ordinary
	delete(store.records, "b")
	s, _ := newAnswerTestServer(t, store, 2)
	for _, tc := range []struct {
		name, args, status string
		date, structured   bool
		day                int
		reads              int
		err                error
	}{
		{"trimmed ninth text", `{"id":"a","with_texts":true}`, "it has not taken place yet", true, true, 16, 1, nil},
		{"later run with texts disabled", `{"id":"a","with_texts":false}`, "this event is over", true, true, 18, 1, nil},
		{"selected keys", `{"id":"a","with_texts":true,"text_keys":["description_0"]}`, "it has not taken place yet", true, true, 16, 1, nil},
		{"no request date", `{"id":"a"}`, "", false, true, 0, 0, nil},
		{"plain loop", `{"id":"a"}`, "", true, false, 16, 0, nil},
		{"expiry on an ordinary product", `{"id":"b","with_texts":true}`, "", true, true, 16, 0, nil},
		{"unavailable read", `{"id":"a"}`, "", true, true, 16, 1, errors.New("fixture read failure")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := withScope(t.Context(), graph.Exact(answerTestDomain))
			if tc.structured {
				ctx = context.WithValue(ctx, answerModeKey{}, &answerLoopState{})
			}
			if tc.date {
				ctx = context.WithValue(ctx, responseDateKey{}, eventRunDate(tc.day))
			}
			store.reads, store.readErr = nil, tc.err
			result, err := s.toolGetProduct(ctx, json.RawMessage(tc.args))
			if err != nil {
				t.Fatal(err)
			}
			wire, err := json.Marshal(result)
			if err != nil || len(wire) > agentResultBudget {
				t.Fatalf("wire size = %d, err = %v", len(wire), err)
			}
			out := decodeAnswerToolResult[struct {
				Event *struct {
					Status string
					Dates  json.RawMessage
				} `json:"event"`
			}](t, string(wire))
			if tc.status == "" {
				if out.Event != nil {
					t.Fatalf("unexpected event: %+v", out.Event)
				}
			} else if out.Event == nil || !strings.Contains(out.Event.Status, tc.status) ||
				string(out.Event.Dates) != fmt.Sprintf(`[{"date":"2026-04-17","key":"event_date","past":%t}]`, tc.status == "this event is over") {
				t.Fatalf("event = %+v, want %s on 2026-04-17", out.Event, tc.status)
			}
			if len(store.reads) != tc.reads {
				t.Errorf("event reads = %v, want %d", store.reads, tc.reads)
			}
			if len(store.reads) == 1 && !slices.Equal(store.reads[0], []string{"a"}) {
				t.Errorf("lookup IDs = %v, want [a]", store.reads[0])
			}
			if tc.name == "trimmed ninth text" && (result.(productDetailOut).TextsOmitted == 0 || len(result.(productDetailOut).Texts) >= 8) {
				t.Fatal("fixture did not exercise fitting")
			}
		})
	}
}

func TestEventSearchWire(t *testing.T) {
	for _, route := range []string{"responses", "ask"} {
		t.Run(route, func(t *testing.T) {
			store := newEventJourneyStore()
			setEventText(store, "a", "2026-04-15")
			setEventText(store, "b", "2026-04-17")
			store.products = func(context.Context, string, string, int) ([]graph.Product, error) {
				return []graph.Product{store.details["a"].Product}, nil
			}
			store.texts = func(context.Context, []float64, string, int, []string) (graph.ProductTextSearchResult, error) {
				return graph.ProductTextSearchResult{Hits: []graph.ProductTextHit{{
					ID: "b", ProductID: lampB, Title: store.details["b"].Title,
					Matched: []graph.MatchedProductText{{ProductText: graph.ProductText{Key: "description", Text: "Fixture course"}}},
				}}}, nil
			}
			s, stub := newAnswerTestServer(t, store, 2, toolCallReply("search", "search", lampSearch), contentReply("Two editions."))
			s.cfg.Agent.AnswerEnabled, s.cfg.Agent.AskView, s.cfg.ProductText.Search = true, true, true
			s.emb = graphtest.ProductTextEmbedder{}
			s.clock = func() time.Time { return eventRunDate(16) }
			var evidence []EvidenceItem
			if route == "responses" {
				out := checkResponse(t, postResponse(s, fullResponseInput))
				evidence = decodeAnswerToolResult[[]EvidenceItem](t, string(out["tool_calls"]))
			} else {
				w := postAsk(t, s.AskHandler(), `{"question":"Find courses","domain":"catalog"}`)
				expectAnswerHTTP(t, w, http.StatusOK, "", "")
				evidence = decodeAnswerToolResult[AskResponse](t, w.Body.String()).Evidence
			}
			stub.srv.Close()
			if len(evidence) != 1 || string(evidence[0].Result) != answerToolResults(t, stub, 1)["search"] {
				t.Fatalf("tool evidence differs from the model's evidence: %+v", evidence)
			}
			got := decodeAnswerToolResult[struct {
				Hits []struct {
					Match string
					Event *eventdate.Result
				}
			}](t, string(evidence[0].Result))
			if len(got.Hits) != 2 || got.Hits[0].Match != "title" || got.Hits[1].Match != "meaning" ||
				got.Hits[0].Event == nil || !strings.Contains(got.Hits[0].Event.Status, "this event is over") ||
				got.Hits[1].Event == nil || !strings.Contains(got.Hits[1].Event.Status, "it has not taken place yet") {
				t.Fatalf("edition evidence = %s", evidence[0].Result)
			}
			if len(store.reads) != 1 || !slices.Equal(store.reads[0], []string{"a", "b"}) {
				t.Errorf("event reads = %v, want one batch with both hits", store.reads)
			}
		})
	}
}

func TestEventCardGateAcrossTurns(t *testing.T) {
	const unknownID = "shop.example:1004"
	fixture := newEventJourneyStore()
	setEventText(fixture, "a", "17 April 2026")
	setEventText(fixture, "b", "17 April 2026")
	setEventText(fixture, "c", "17–19 April 2026")
	fixture.products = func(context.Context, string, string, int) ([]graph.Product, error) {
		return []graph.Product{fixture.details["a"].Product, fixture.details["b"].Product, fixture.details["c"].Product, fixture.details["d"].Product}, nil
	}
	s, _ := newAnswerTestServer(t, fixture, 2,
		toolCallReply("search", "search", lampSearch),
		contentReply("First course [["+lampA+"]] starts on 17 April."),
		contentReply("First [["+lampA+"]] and second [[!alt: "+lampB+"]] are over. The series [["+lampC+"]] has one date left. The date for the last course [["+unknownID+"]] is undocumented."),
	)
	s.cfg.Agent.AnswerEnabled = true
	s.cfg.Agent.AnswerMaxProducts = 4
	today := eventRunDate(17)
	s.clock = func() time.Time { return today }
	store := conversation.NewMemory(conversation.MemoryOptions{})
	s.SetConversationStore(store)
	first := checkResponse(t, postResponse(s, responseBody(`,"include":["all"]`)))
	assertTermCards(t, first, []string{lampA})
	today = eventRunDate(18)
	second := checkResponse(t, postResponse(s, `{"input":"What is still to come?","domain":"catalog","include":["all"],"previous_response_id":`+string(first["id"])+`}`))
	assertTermCards(t, second, []string{lampC, unknownID})
	if !strings.Contains(string(second["output_text"]), "are over") || string(second["tool_calls"]) != "[]" {
		t.Errorf("second turn text or tool evidence changed: %v", second)
	}
	turns := requireCompactionReplay(t, store, responseID(t, second), 2).Turns
	if !slices.Equal(turns[0].Cards, []string{lampA}) || len(turns[0].Evidence.Products) != 4 ||
		!slices.Equal(turns[1].Cards, []string{lampC, unknownID}) ||
		!slices.Equal(turns[1].Evidence.CitedProducts, []string{lampC, unknownID}) {
		t.Errorf("stored turn evidence = %+v", turns)
	}
	if len(fixture.reads) != 4 || !slices.Equal(fixture.reads[1], []string{"a"}) ||
		!slices.Equal(fixture.reads[2], []string{"d", "a", "b", "c"}) ||
		!slices.Equal(fixture.reads[3], []string{"a", "c", "d", "b"}) {
		t.Errorf("event reads = %v, want search, gate, replay and gate", fixture.reads)
	}
}

func TestEventCardReadFailure(t *testing.T) {
	store := newEventJourneyStore()
	store.readErr = errors.New("fixture event read failure")
	s, _ := newAnswerTestServer(t, store, 2,
		toolCallReply("read", "get_product", `{"id":"a"}`),
		contentReply("The course [["+lampA+"]] starts on 17 April."),
	)
	s.cfg.Agent.AnswerEnabled = true
	s.clock = func() time.Time { return eventRunDate(16) }
	expectAnswerHTTP(t, postResponse(s, fullResponseInput), http.StatusBadGateway, "hydration_error", "")
	if len(store.reads) != 2 || !slices.Equal(store.reads[0], []string{"a"}) || !slices.Equal(store.reads[1], []string{"a"}) {
		t.Errorf("event reads = %v, want a best-effort tool read and a required card read", store.reads)
	}
}

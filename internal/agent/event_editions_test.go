package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alessiosavi/go-knowledge-graph/internal/eventdate"
	"github.com/alessiosavi/go-knowledge-graph/internal/graph"
)

type editionEvidence struct {
	ID, Title, Date string
}

func TestEventLaterEditions(t *testing.T) {
	store := newEventJourneyStore()
	const title = "Caffè Filter Brewing Course"
	base := store.details["a"]
	base.Title = title
	store.details["a"] = base
	store.records["a"] = graph.EventProduct{Title: title}
	setEventText(store, "a", "2026-04-15")
	var candidates []graph.Product
	for _, tc := range []struct {
		id, title, dates string
	}{
		{"later", title, "2026-04-21"},
		{"past", title, "2026-04-12"},
		{"far", title, "2026-05-10"},
		{"different", "Advanced Roasting Course", "2026-04-16"},
		{"ordinary", title, ""},
		{"other-store", title, "2026-04-16"},
		{"a", title, "2026-04-15"},
		{"later-first", title, "2026-04-19; 2026-04-28"},
		{"similar", "North Caffe Filter Brewing 18 April", "2026-04-18"},
		{"numeric", title, "05/06/2026"},
		{"farthest", title, "2026-05-20"},
		{"mixed", title, "2026-04-10; 2026-05-01"},
	} {
		candidate := base.Product
		candidate.ID, candidate.Title = tc.id, tc.title
		switch tc.id {
		case "other-store":
			candidate.Store = "other.example"
		case "ordinary":
			candidate.Category = "Brewing accessories"
		}
		if tc.id != "ordinary" {
			store.records[tc.id] = graph.EventProduct{Title: tc.title}
			setEventText(store, tc.id, tc.dates)
		}
		candidates = append(candidates, candidate)
	}
	var searchCalls int
	var deadline time.Time
	store.products = func(ctx context.Context, query, domain string, limit int) ([]graph.Product, error) {
		searchCalls++
		if query != title || domain != base.Domain || limit != 50 {
			t.Errorf("title search = (%q, %q, %d)", query, domain, limit)
		}
		var ok bool
		deadline, ok = ctx.Deadline()
		if !ok || time.Until(deadline) > productSearchTimeout {
			t.Errorf("title lookup deadline = %v", deadline)
		}
		return candidates, nil
	}
	store.beforeEventRead = func(ctx context.Context, ids []string) error {
		if !slices.Equal(ids, []string{"a"}) {
			if readDeadline, ok := ctx.Deadline(); !ok || !readDeadline.Equal(deadline) {
				t.Errorf("date read deadline %v differs from title lookup deadline %v", readDeadline, deadline)
			}
		}
		return nil
	}
	s, _ := newAnswerTestServer(t, store, 2)
	event := callEventProduct(t, s, true)
	got := decodeAnswerToolResult[[]editionEvidence](t, string(event["editions_still_to_come"]))
	want := []editionEvidence{
		{"similar", "North Caffe Filter Brewing 18 April", "2026-04-18"},
		{"later-first", title, "2026-04-19"},
		{"later", title, "2026-04-21"},
		{"mixed", title, "2026-05-01"},
		{"numeric", title, "05/06/2026"},
	}
	if !slices.Equal(got, want) {
		t.Errorf("later editions = %+v, want %+v", got, want)
	}
	wantBatch := []string{"later", "past", "far", "ordinary", "later-first", "similar", "numeric", "farthest", "mixed"}
	if searchCalls != 1 || len(store.reads) != 2 || !slices.Equal(store.reads[1], wantBatch) {
		t.Errorf("title searches = %d, date reads = %v, want 1 search and a single candidate batch %v", searchCalls, store.reads, wantBatch)
	}
}

func TestEventLaterEditionsAvailability(t *testing.T) {
	for _, tc := range []struct {
		name, date, wantStatus, wantList string
		requestDate, wantSearch          bool
	}{
		{"none", "2026-04-15", "this event is over", `[]`, true, true},
		{"only past", "2026-04-15", "this event is over", `[]`, true, true},
		{"empty title word set", "2026-04-15", "this event is over", `[]`, true, true},
		{"search failure", "2026-04-15", "this event is over", ``, true, true},
		{"batch failure", "2026-04-15", "this event is over", ``, true, true},
		{"batch timeout", "2026-04-15", "this event is over", ``, true, true},
		{"future", "2026-04-17", "it has not taken place yet", ``, true, false},
		{"mixed", "2026-04-15; 2026-04-17", "others are still to come", ``, true, false},
		{"missing date", "", "no readable date", `[{"id":"b","title":"Fixture course","date":"2026-04-17"}]`, true, true},
		{"undated request", "2026-04-15", ``, ``, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newEventJourneyStore()
			setEventText(store, "a", tc.date)
			setEventText(store, "b", "2026-04-17")
			base, candidate := store.details["a"], store.details["b"].Product
			if tc.name == "only past" {
				setEventText(store, "b", "2026-04-14")
			}
			if tc.name == "empty title word set" {
				base.Title = "The ١٢ and 2026"
				store.details["a"] = base
				candidate.Title = base.Title
			}
			var searches atomic.Int32
			store.products = func(context.Context, string, string, int) ([]graph.Product, error) {
				searches.Add(1)
				switch tc.name {
				case "none":
					return nil, nil
				case "search failure":
					return nil, errors.New("fixture title search failure")
				default:
					return []graph.Product{candidate}, nil
				}
			}
			store.beforeEventRead = func(ctx context.Context, ids []string) error {
				if slices.Equal(ids, []string{"b"}) {
					switch tc.name {
					case "batch failure":
						return errors.New("fixture batch read failure")
					case "batch timeout":
						select {
						case <-ctx.Done():
						case <-time.After(time.Second):
							t.Error("candidate read context did not time out")
						}
					}
				}
				return nil
			}
			s, _ := newAnswerTestServer(t, store, 2)
			event := callEventProduct(t, s, tc.requestDate)
			if !strings.Contains(string(event["status"]), tc.wantStatus) || string(event["editions_still_to_come"]) != tc.wantList {
				t.Errorf("event = %s, want status %s and editions_still_to_come %s", answerJSON(t, event), tc.wantStatus, tc.wantList)
			}
			if n := searches.Load(); (n == 1) != tc.wantSearch || n > 1 {
				t.Errorf("title searches = %d, want lookup = %t", n, tc.wantSearch)
			}
		})
	}
}

func callEventProduct(t *testing.T, s *Server, dated bool) map[string]json.RawMessage {
	t.Helper()
	ctx := withScope(t.Context(), graph.Exact(answerTestDomain))
	ctx = context.WithValue(ctx, answerModeKey{}, &answerLoopState{})
	if dated {
		ctx = context.WithValue(ctx, responseDateKey{}, eventRunDate(16))
	}
	result, err := s.toolGetProduct(ctx, json.RawMessage(`{"id":"a"}`))
	if err != nil {
		t.Fatal(err)
	}
	return decodeAnswerToolResult[struct {
		Event map[string]json.RawMessage `json:"event"`
	}](t, answerJSON(t, result)).Event
}

func TestEventLaterEditionsResponseWire(t *testing.T) {
	store := newEventJourneyStore()
	setEventText(store, "a", "2026-04-15")
	setEventText(store, "b", "2026-04-17")
	store.products = func(context.Context, string, string, int) ([]graph.Product, error) {
		return []graph.Product{store.details["b"].Product}, nil
	}
	detail := store.details["a"]
	detail.ProductTextFields = &graph.ProductTextFields{}
	for i := range 8 {
		detail.Texts = append(detail.Texts, graph.ProductText{Key: fmt.Sprintf("description_%d", i), Text: strings.Repeat("<", 8192)})
	}
	store.details["a"] = detail
	s, stub := newAnswerTestServer(t, store, 3,
		toolCallReply("old", "get_product", `{"id":"a","with_texts":true}`),
		toolCallReply("next", "get_product", `{"id":"b"}`),
		contentReply("The next edition [["+lampB+"]] is on 17 April."),
	)
	s.cfg.Agent.AnswerEnabled = true
	s.clock = func() time.Time { return eventRunDate(16) }
	out := checkResponse(t, postResponse(s, `{"input":"When is the next edition of Fixture course?","domain":"catalog","include":["all"]}`))
	stub.srv.Close()
	assertTermCards(t, out, []string{lampB})
	evidence := decodeAnswerToolResult[[]EvidenceItem](t, string(out["tool_calls"]))
	if len(evidence) != 2 || string(evidence[0].Result) != answerToolResults(t, stub, 1)["old"] ||
		string(evidence[1].Result) != answerToolResults(t, stub, 2)["next"] {
		t.Fatalf("tool evidence differs from the model's evidence: %+v", evidence)
	}
	got := decodeAnswerToolResult[struct {
		Event        map[string]json.RawMessage `json:"event"`
		TextsOmitted int                        `json:"texts_omitted"`
	}](t, string(evidence[0].Result))
	if got.TextsOmitted != 8 || string(got.Event["editions_still_to_come"]) != `[{"id":"b","title":"Fixture course","date":"2026-04-17"}]` {
		t.Errorf("fitted result lost later editions or did not drop all texts: %s", evidence[0].Result)
	}
	if string(got.Event["dates"]) != `[{"date":"2026-04-15","key":"event_date","past":true}]` {
		t.Errorf("past date evidence = %s", got.Event["dates"])
	}
}

func TestEventLaterEditionsUseFirstUpcomingDate(t *testing.T) {
	store := newEventJourneyStore()
	setEventText(store, "a", "2026-04-15")
	var schedule []string
	for day := 17; day <= 25; day++ {
		schedule = append(schedule, fmt.Sprintf("2026-04-%02d", day))
	}
	setEventText(store, "b", strings.Join(schedule, "; "))
	setEventText(store, "c", "2026-04-18")
	store.products = func(context.Context, string, string, int) ([]graph.Product, error) {
		return []graph.Product{store.details["c"].Product, store.details["b"].Product}, nil
	}
	s, _ := newAnswerTestServer(t, store, 2)
	event := callEventProduct(t, s, true)
	got := decodeAnswerToolResult[[]editionEvidence](t, string(event["editions_still_to_come"]))
	want := []editionEvidence{{"b", "Fixture course", "2026-04-17"}, {"c", "Fixture course", "2026-04-18"}}
	if !slices.Equal(got, want) {
		t.Errorf("later editions = %+v, want %+v", got, want)
	}
}

func TestEventLaterEditionTitlesFitProductBudget(t *testing.T) {
	store := newEventJourneyStore()
	original := store.details["a"]
	original.Title = "Fixture course " + strings.Repeat("<è", 1500)
	store.details["a"] = original
	setEventText(store, "a", "2026-04-15")
	var candidates []graph.Product
	for i := range 3 {
		candidate := original.Product
		candidate.ID, candidate.Title = fmt.Sprintf("candidate-%d", i), fmt.Sprintf("%s %d", original.Title, i)
		store.records[candidate.ID] = graph.EventProduct{Title: candidate.Title}
		setEventText(store, candidate.ID, "2026-04-17")
		candidates = append(candidates, candidate)
	}
	store.products = func(context.Context, string, string, int) ([]graph.Product, error) { return candidates, nil }
	s, _ := newAnswerTestServer(t, store, 2)
	event := callEventProduct(t, s, true)
	got := decodeAnswerToolResult[[]editionEvidence](t, string(event["editions_still_to_come"]))
	wantTitle := string([]rune(original.Title)[:200])
	if len(got) != len(candidates) {
		t.Fatalf("later editions = %d, want %d", len(got), len(candidates))
	}
	for _, edition := range got {
		if edition.Title != wantTitle {
			t.Errorf("%s title = %q, want %q", edition.ID, edition.Title, wantTitle)
		}
	}
}

func TestEventLaterEditionsYieldToProductBudget(t *testing.T) {
	store := newEventJourneyStore()
	original := store.details["a"]
	original.Title = "Fixture course " + strings.Repeat("<", 3950)
	original.Brand, original.Link = strings.Repeat("X", 2400), "https://shop.example/"+strings.Repeat("x", 2300)
	store.details["a"] = original
	store.records["a"] = graph.EventProduct{Title: original.Title}
	setEventText(store, "a", "2026-04-15")
	var candidates []graph.Product
	for i := range laterEditionLimit {
		candidate := original.Product
		candidate.ID = fmt.Sprintf("%032x", i+2)
		candidates = append(candidates, candidate)
		store.records[candidate.ID] = graph.EventProduct{Title: candidate.Title}
		setEventText(store, candidate.ID, "2026-04-17")
	}
	store.products = func(context.Context, string, string, int) ([]graph.Product, error) { return candidates, nil }
	s, _ := newAnswerTestServer(t, store, 2)
	ctx := context.WithValue(withScope(t.Context(), graph.Exact(answerTestDomain)), answerModeKey{}, &answerLoopState{})
	ctx = context.WithValue(ctx, responseDateKey{}, eventRunDate(16))
	out, err := s.toolGetProduct(ctx, json.RawMessage(`{"id":"a"}`))
	if err != nil {
		t.Fatalf("editions broke get_product: %v", err)
	}
	detail := out.(productDetailOut)
	if detail.Event == nil || detail.Event.State != eventdate.AllDatesPast || len(detail.Event.LaterEditions) == 0 || len(detail.Event.LaterEditions) >= laterEditionLimit {
		t.Fatalf("event = %+v, want its status and the first editions that fit", detail.Event)
	}
	if wire, err := json.Marshal(detail); err != nil || len(wire) > agentResultBudget {
		t.Fatalf("result has %d bytes (%v)", len(wire), err)
	}
}

func TestEventLaterEditionsYieldToRequestedText(t *testing.T) {
	store := newEventJourneyStore()
	original := store.details["a"]
	setEventText(store, "a", "2026-04-15")
	s, _ := newAnswerTestServer(t, store, 2)
	read := func(text string) productDetailOut {
		original.ProductTextFields = &graph.ProductTextFields{Texts: []graph.ProductText{{Key: "prerequisites", Text: text}}}
		store.details["a"] = original
		ctx := context.WithValue(withScope(t.Context(), graph.Exact(answerTestDomain)), answerModeKey{}, &answerLoopState{})
		ctx = context.WithValue(ctx, responseDateKey{}, eventRunDate(16))
		out, err := s.toolGetProduct(ctx, json.RawMessage(`{"id":"a","with_texts":true,"text_keys":["prerequisites"]}`))
		if err != nil {
			t.Fatal(err)
		}
		return out.(productDetailOut)
	}
	text := strings.Repeat("x", agentResultBudget-len(answerJSON(t, read("")))-20)
	var candidates []graph.Product
	for i := range laterEditionLimit {
		candidate := original.Product
		candidate.ID, candidate.Title = fmt.Sprintf("candidate-%d", i), fmt.Sprintf("%s %d", original.Title, i)
		store.records[candidate.ID] = graph.EventProduct{Title: candidate.Title}
		setEventText(store, candidate.ID, "2026-04-17")
		candidates = append(candidates, candidate)
	}
	store.products = func(context.Context, string, string, int) ([]graph.Product, error) { return candidates, nil }
	if out := read("short"); len(out.Event.LaterEditions) != laterEditionLimit {
		t.Fatalf("fixture found %d editions, want %d", len(out.Event.LaterEditions), laterEditionLimit)
	}
	out := read(text)
	if len(out.Texts) != 1 || out.Texts[0].Text != text || out.TextsOmitted != 0 {
		t.Errorf("requested text gave way to editions: %d texts, %d omitted", len(out.Texts), out.TextsOmitted)
	}
	if out.Event == nil || out.Event.State != eventdate.AllDatesPast || out.Event.LaterEditions != nil {
		t.Errorf("event = %+v, want its status and no edition list, because an empty list says that none exist", out.Event)
	}
}

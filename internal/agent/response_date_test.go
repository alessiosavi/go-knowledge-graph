package agent

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/alessiosavi/go-knowledge-graph/internal/conversation"
	"github.com/alessiosavi/go-knowledge-graph/internal/graph"
)

const wantEventRule = "- Today is %s (UTC). Courses and events carry an \"event\" field in search hits and product records. Its status is the server's comparison of their dates with today and is always right: follow it and never work it out yourself. Do not mention the field.\n" +
	"- When you name a course or event, write its date and say whether it has taken place or is still to come, as its status says. If neither its record nor a passage gives a date, say that the date is not documented; the date a document was received or updated is not an event date.\n" +
	"- Never offer a course or event that is over. Open the one of editions_still_to_come in its record that fits best and offer it with its date; if that list is empty, say that no later edition is listed.\n" +
	"- For an event you know only from a passage, open its record and follow its status.\n"

const wantReadingRule = "- For each product you mark, write what it is and which of the requested properties you read in its record or in a passage, with the variants, sizes or codes that matter for the question. Do not give a bare list of names. If a requested property is missing or uncertain, say so beside that product.\n"
const wantContradictionRule = " contradict each other, say which says what; never state that they agree or match, or that one confirms the other."

func TestResponseEventRuleAfterToolRound(t *testing.T) {
	const lookup = `{"id":"a"}`
	for _, tc := range []struct {
		name      string
		eventTurn int // First one-based provider request containing the rule, or zero.
		stream    bool
	}{
		{name: "ordinary"},
		{name: "search", eventTurn: 2},
		{name: "open", eventTurn: 3},
		{name: "ask_view_stream", eventTurn: 2, stream: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eventStore := newEventJourneyStore()
			var store graphStore = answerJourneyProductDetailsStore()
			if tc.eventTurn != 0 {
				store = eventStore
			}
			if tc.eventTurn == 2 {
				eventStore.products = func(context.Context, string, string, int) ([]graph.Product, error) {
					return []graph.Product{eventStore.details["a"].Product}, nil
				}
			}
			s, stub := newAnswerTestServer(t, store, 2,
				toolCallReply("search", "search", lampSearch), toolCallReply("open", "get_product", lookup),
				contentReply("Fixture answer."))
			s.cfg.Agent.AnswerEnabled, s.cfg.Agent.AskView, s.cfg.Agent.Stream = true, tc.stream, tc.stream
			// The first tool round crosses midnight in UTC.
			start := time.Date(2026, 12, 25, 0, 59, 59, 0, time.FixedZone("fixture", 3600))
			clockReads := 0
			s.clock = func() time.Time {
				now := start.Add(time.Duration(clockReads) * time.Second)
				clockReads++
				return now
			}
			if tc.stream {
				stub.withStream(sseToolWhole("search", "search", lampSearch), sseDone)
				stub.withStream(sseToolWhole("open", "get_product", lookup), sseDone)
				stub.withStream(sseContent("Fixture answer."), sseDone)
				w := doReq(t, s.AskHandler(), http.MethodPost, "/v1/agent/ask",
					`{"question":"Find lamps","domain":"catalog"}`, map[string]string{"Accept": askSSE})
				events := parseSSE(t, w.Body.String())
				if w.Code != http.StatusOK || len(events) == 0 || events[len(events)-1].name != "done" {
					t.Fatalf("stream status = %d, events = %v", w.Code, events)
				}
			} else {
				checkResponse(t, postResponse(s, fullResponseInput))
			}
			if clockReads != 1 {
				t.Errorf("clock reads = %d, want 1", clockReads)
			}
			systems := responseDateSystems(t, stub, 3)
			base := buildResponsePrompts(withScope(t.Context(), graph.Exact(answerTestDomain)), s.cfg, responsePromptInput{
				input: "Find lamps", maxProducts: s.cfg.Agent.AnswerProductLimit(), callLimit: s.cfg.Agent.ToolCallLimit(),
			})
			for i, system := range systems {
				active := tc.eventTurn > 0 && i+1 >= tc.eventTurn
				day := ""
				if active {
					day = "2026-12-24"
				}
				assertResponseDateRules(t, system, day)
				want := base.messages[0].Content
				if i == 2 {
					want = base.finalSystem
				}
				if !active && system != want {
					t.Errorf("turn %d differs from its no-event baseline", i+1)
				}
				if tc.stream && stub.requests[i]["stream"] != true {
					t.Errorf("turn %d was not streamed", i+1)
				}
			}
		})
	}
}

func TestResponseEventRuleFromReference(t *testing.T) {
	for _, source := range []string{"ledger", "on_screen"} {
		for _, fail := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/fail=%t", source, fail), func(t *testing.T) {
				logs := captureAskLogs(t)
				store := newEventJourneyStore()
				store.products = func(context.Context, string, string, int) ([]graph.Product, error) {
					return []graph.Product{store.details["a"].Product}, nil
				}
				reply := contentReply("Fixture answer.")
				replies := []stubResponse{reply}
				if source == "ledger" {
					replies = append([]stubResponse{toolCallReply("search", "search", lampSearch), reply}, replies...)
				}
				s, stub := newAnswerTestServer(t, store, 2, replies...)
				s.cfg.Agent.AnswerEnabled = true
				s.clock = func() time.Time { return eventRunDate(16) }
				s.SetConversationStore(conversation.NewMemory(conversation.MemoryOptions{}))
				input := responseBody(`,"context":{"product_ids":["` + lampA + `"]}`)
				requests := 1
				if source == "ledger" {
					first := checkResponse(t, postResponse(s, responseBody("")))
					input = `{"input":"What about this one?","domain":"catalog","store":false,"previous_response_id":` + string(first["id"]) + `}`
					requests = 3
				}
				store.reads = nil
				store.beforeEventRead = func(ctx context.Context, _ []string) error {
					if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) > productSearchTimeout {
						t.Errorf("event lookup lacks its deadline: %v", deadline)
					}
					if fail {
						return errors.New("fixture event lookup failed")
					}
					return nil
				}
				out := checkResponse(t, postResponse(s, input))
				if got := string(out["output_text"]); got != `"Fixture answer."` {
					t.Errorf("answer = %s", got)
				}
				day := "2026-04-16"
				if fail {
					day = ""
				}
				assertResponseDateRules(t, responseDateSystems(t, stub, requests)[requests-1], day)
				if len(store.reads) != 1 || strings.Join(store.reads[0], ",") != "a" {
					t.Errorf("reference event reads = %v, want [[a]]", store.reads)
				}
				if strings.Contains(logs.String(), "agent: event date evidence unavailable") != fail {
					t.Errorf("unexpected event lookup warning: %s", logs)
				}
			})
		}
	}
}

func TestResponseEventRuleFitsTokenBudget(t *testing.T) {
	run := func(limit int) (*llmStub, []string) {
		store := newEventJourneyStore()
		detail := store.details["a"]
		detail.ProductTextFields = &graph.ProductTextFields{Texts: []graph.ProductText{
			{Key: "description", Text: strings.Repeat("training ", 180)},
		}}
		store.details["a"] = detail
		s, stub := newAnswerTestServer(t, store, 2,
			toolCallReply("open", "get_product", `{"id":"a","with_texts":true}`), contentReply("Fixture answer."))
		s.cfg.Agent.AnswerEnabled, s.cfg.Agent.CompactTokens = true, limit
		s.clock = func() time.Time { return eventRunDate(16) }
		checkResponse(t, postResponse(s, fullResponseInput))
		return stub, responseDateSystems(t, stub, 2)
	}

	unlimited, _ := run(0)
	// Allow the first request and a continuation without the added rule.
	// The larger tool-bearing continuation must take the tools-less path.
	limit := (len(unlimited.requestBodies[1]) - len(wantEventRule)/2) / int(minBytesPerPromptToken)
	maxBytes := limit * int(minBytesPerPromptToken)
	if len(unlimited.requestBodies[0]) > maxBytes || unlimited.requests[1]["tools"] == nil {
		t.Fatal("fixture does not fit its first request and tool-bearing continuation")
	}
	bounded, systems := run(limit)
	if bounded.requests[1]["tools"] != nil || len(bounded.requestBodies[1]) > maxBytes ||
		len(answerToolResults(t, bounded, 1)) != 1 {
		t.Fatal("the event rule must trigger an in-budget final turn with the event evidence")
	}
	assertResponseDateRules(t, systems[1], "2026-04-16")
}

type termEventPromptStore struct {
	*termStepStore
	records map[string]graph.EventProduct
}

func (s termEventPromptStore) EventProducts(_ context.Context, ids []string) (map[string]graph.EventProduct, error) {
	out := make(map[string]graph.EventProduct)
	for _, id := range ids {
		if record, found := s.records[id]; found {
			out[id] = record
		}
	}
	return out, nil
}

func TestResponseEventRuleAfterCallerAndTermRules(t *testing.T) {
	for _, tc := range []struct {
		name     string
		mode     instructionsMode
		onScreen bool
	}{
		{name: "append/after_open", mode: instructionsAppend},
		{name: "replace/after_open", mode: instructionsReplace},
		{name: "append/from_reference", mode: instructionsAppend, onScreen: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, stub, sim, startup := newTermStepServer(t,
				toolCallReply("course", "get_product", `{"id":"d"}`), contentReply("Fixture answer."))
			s.SetVocabulary(startup)
			detail := sim.details["d"]
			detail.Category = "Training courses"
			sim.details["d"] = detail
			s.store = termEventPromptStore{sim, map[string]graph.EventProduct{"d": {Title: "Fixture course"}}}
			s.clock = func() time.Time { return eventRunDate(16) }
			input := map[string]any{
				"input": termJourneyPhrase + " drive", "store": false,
				"instructions_mode": tc.mode, "instructions": "Use short paragraphs.",
			}
			day := ""
			if tc.onScreen {
				input["context"] = AnswerContext{ProductIDs: []string{detail.ProductID}}
				day = "2026-04-16"
			}
			checkResponse(t, termPost(s, t.Context(), input))
			systems := responseDateSystems(t, stub, 2)
			assertResponseDateRules(t, systems[0], day)
			assertResponseDateRules(t, systems[1], "2026-04-16")
			for _, system := range systems {
				term := strings.Index(system, "Use this meaning.")
				tag := responseCallerTag.FindStringSubmatch(system)
				if len(tag) != 2 || term < 0 {
					t.Fatalf("missing term rule or caller delimiter: %s", system)
				}
				block := tag[0] + `Use short paragraphs.</caller_instructions nonce="` + tag[1] + `">`
				if !strings.Contains(system[:term], block) {
					t.Errorf("caller block must precede the term rule: %s", system)
				}
			}
		})
	}
}

func responseDateSystems(t *testing.T, stub *llmStub, count int) []string {
	t.Helper()
	stub.srv.Close()
	if len(stub.requests) != count {
		t.Fatalf("provider calls = %d, want %d", len(stub.requests), count)
	}
	systems := make([]string, count)
	for i, req := range stub.requests {
		systems[i] = requestMessages(t, req)[0]["content"].(string)
	}
	return systems
}

func assertResponseDateRules(t *testing.T, system, today string) {
	t.Helper()
	for _, rule := range []string{wantReadingRule, wantContradictionRule} {
		if got := strings.Count(system, rule); got != 1 {
			t.Errorf("prompt contains %d copies of %q, want 1", got, rule)
		}
	}
	if today == "" {
		if strings.Contains(system, "Today is") || strings.Contains(system, " event") || strings.Contains(system, `"event"`) {
			t.Error("prompt contains event guidance")
		}
		return
	}
	if !strings.HasSuffix(system, fmt.Sprintf(wantEventRule, today)) || strings.Count(system, "- Today is ") != 1 {
		t.Errorf("prompt must end with one event rule dated %s", today)
	}
}

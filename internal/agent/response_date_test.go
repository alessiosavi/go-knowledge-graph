package agent

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/alessiosavi/go-knowledge-graph/internal/vocabulary"
)

const wantEventRule = "- Today is %s (UTC). In search hits and product records, courses and events carry an \"event\" field: the server has already compared their dates with today. all_dates_past means that the event is over, all_dates_ahead that it has not taken place yet, some_dates_ahead that some of its dates are over and others are not, no_date that the record has no readable date. Take this as given and never work it out yourself.\n" +
	"- In every answer that names a course or event, also when the question is only about its content, write its date and say, in a normal sentence in the shopper's language, that it has taken place or that it is still to come. Never write the event field, its names or its values in the answer. When neither the record nor a passage gives a date, say that the date is not documented. The date on which a document was received is not an event date.\n" +
	"- A course or event that is over: say so and do not offer it as available. Its record lists under later_editions the events with nearly the same title that are still to come: open the first one that fits the question and offer it with its date. When that list is empty, say that no later edition is listed, and do not search for one. An offer whose date has passed is over too.\n" +
	"- When you read an event date only in a passage, open the record of that course or event and use its status. If there is no record, compare the year first, then the month, then the day.\n"
const wantReadingRule = "- For each product you mark, write what it is and which of the requested properties you read in its record or in a passage, with the variants, sizes or codes that matter for the question. Do not give a bare list of names. If a requested property is missing or uncertain, say so beside that product.\n"
const wantContradictionRule = " contradict each other, say which says what; never state that they agree or match, or that one confirms the other."

func TestResponseDateLine(t *testing.T) {
	for _, day := range []string{"2025-10-15", "2026-01-01", "2026-12-31", "0001-01-01"} {
		t.Run(day, func(t *testing.T) {
			ctx, cfg, in := responsePromptFixture(t)
			if day != "0001-01-01" {
				day, err := time.Parse(time.DateOnly, day)
				if err != nil {
					t.Fatal(err)
				}
				ctx = context.WithValue(ctx, responseDateKey{}, day)
			}
			prompt := renderResponsePrompts(ctx, cfg, in, "0000000000000000")
			for _, system := range []string{prompt.messages[0].Content, prompt.finalSystem} {
				assertResponseDateRules(t, system, day)
				if !strings.HasSuffix(system, fmt.Sprintf(wantEventRule, day)) {
					t.Error("prompt must end with the date and event rules")
				}
			}
		})
	}
}

func TestResponseDateRules(t *testing.T) {
	for _, mode := range []instructionsMode{"", instructionsAppend, instructionsReplace} {
		for _, conversation := range []bool{false, true} {
			for _, domain := range []bool{false, true} {
				for _, tradeTerm := range []bool{false, true} {
					t.Run(fmt.Sprintf("%s/conversation=%t/domain=%t/trade-term=%t", mode, conversation, domain, tradeTerm), func(t *testing.T) {
						ctx, cfg, in := responsePromptFixture(t)
						in.mode = mode
						if mode == "" {
							in.instructions = ""
						}
						if !conversation {
							in.reference = responsePromptReference{}
						}
						if !domain {
							ctx = t.Context()
						}
						prompt := renderResponsePrompts(ctx, cfg, in, "0000000000000000")
						if tradeTerm {
							prompt.appendTermRule(termRule(vocabulary.Decision{Phrase: "fixture term"}, TermRetrievalFailed))
						}
						for _, system := range []string{prompt.messages[0].Content, prompt.finalSystem} {
							assertResponseDateRules(t, system, "0001-01-01")
							if !strings.HasSuffix(system, fmt.Sprintf(wantEventRule, "0001-01-01")) {
								t.Error("the date and event rules must be at the end of the prompt")
							}
						}
					})
				}
			}
		}
	}
}

func TestResponseDateCapturedOncePerRequest(t *testing.T) {
	for _, route := range []string{"responses", "ask"} {
		t.Run(route, func(t *testing.T) {
			// Local time is already the 25th while the first request starts on the 24th UTC.
			beforeMidnight := time.Date(2026, 12, 25, 0, 59, 59, 0, time.FixedZone("fixture", 3600))
			now := beforeMidnight
			s, stub := newAnswerHTTPServer(t, answerJourneyStore(), 1,
				toolCallReply("read", "get_product", `{"id":"a"}`), contentReply("One lamp."),
				contentReply("Another lamp."))
			s.cfg.Agent.AskView = true
			calls := 0
			s.clock = func() time.Time {
				calls++
				start := now
				now = beforeMidnight.Add(time.Second) // Midnight passes during the first request.
				return start
			}
			for i := 1; i <= 2; i++ {
				if route == "responses" {
					checkResponse(t, postResponse(s, validResponseInput))
				} else {
					reply := postAsk(t, s.AskHandler(), `{"question":"Find lamps","domain":"catalog"}`)
					expectAnswerHTTP(t, reply, http.StatusOK, "", "")
				}
				if calls != i {
					t.Errorf("after request %d the clock was read %d times", i, calls)
				}
			}
			stub.srv.Close()
			dates := []string{"2026-12-24", "2026-12-24", "2026-12-25"}
			if len(stub.requests) != len(dates) {
				t.Fatalf("provider calls = %d, want initial, budget-final and new request", len(stub.requests))
			}
			for i, req := range stub.requests {
				system := requestMessages(t, req)[0]["content"].(string)
				assertResponseDateRules(t, system, dates[i])
				if strings.Contains(system, "Do not request more tools.") != (i == 1) {
					t.Errorf("provider turn %d has the wrong budget-final rule", i+1)
				}
			}
		})
	}
}

func assertResponseDateRules(t *testing.T, system, today string) {
	t.Helper()
	for _, rule := range []string{fmt.Sprintf(wantEventRule, today), wantReadingRule, wantContradictionRule} {
		if got := strings.Count(system, rule); got != 1 {
			t.Errorf("prompt contains %d copies of %q, want 1", got, rule)
		}
	}
	if strings.Count(system, "- Today is ") != 1 || strings.Contains(strings.ReplaceAll(system, wantContradictionRule, ""), "agree") {
		t.Error("prompt has a duplicated date or asks the model to claim agreement")
	}
}

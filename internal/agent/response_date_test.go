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

const wantPastEventRule = "- For each course or event you name, write its date and say whether it is over or still ahead. When no date is given, say that the date is not documented. The date on which a document was received is not an event date.\n" +
	"- A course, event or offer that is over: say so and do not offer it as available. Mark it [[!past: product_id]], never [[product_id]], even when the shopper names it, unless the shopper asks about past ones. When the edition you found is over, search once more for a later edition before you answer, and offer only editions still ahead.\n"
const wantReadingRule = "- For each product you mark, write what it is and which of the requested properties you read in its record or in a passage, with the variants, sizes or codes that matter for the question. Do not give a bare list of names. If a requested property is missing or uncertain, say so beside that product.\n"
const wantContradictionRule = " contradict each other, say which says what; never state that they agree or match, or that one confirms the other."

func TestResponseDateLine(t *testing.T) {
	for _, tc := range []struct{ day, line string }{
		{"2025-10-15", "- Today is 2025-10-15 (UTC). Over: every date in 2024 or an earlier year, and every date in 2025 before 15 October. Still ahead: every date in 2025 after 15 October, and every date in 2026 or a later year. Compare the year first, then the month, then the day."},
		{"2026-01-01", "- Today is 2026-01-01 (UTC). Over: every date in 2025 or an earlier year, and every date in 2026 before 1 January. Still ahead: every date in 2026 after 1 January, and every date in 2027 or a later year. Compare the year first, then the month, then the day."},
		{"2026-12-31", "- Today is 2026-12-31 (UTC). Over: every date in 2025 or an earlier year, and every date in 2026 before 31 December. Still ahead: every date in 2026 after 31 December, and every date in 2027 or a later year. Compare the year first, then the month, then the day."},
		{"0001-01-01", "- Today is 0001-01-01 (UTC). Over: every date in 0 or an earlier year, and every date in 1 before 1 January. Still ahead: every date in 1 after 1 January, and every date in 2 or a later year. Compare the year first, then the month, then the day."},
	} {
		t.Run(tc.day, func(t *testing.T) {
			ctx, cfg, in := responsePromptFixture(t)
			if tc.day != "0001-01-01" {
				day, err := time.Parse(time.DateOnly, tc.day)
				if err != nil {
					t.Fatal(err)
				}
				ctx = context.WithValue(ctx, responseDateKey{}, day)
			}
			prompt := renderResponsePrompts(ctx, cfg, in, "0000000000000000")
			for _, system := range []string{prompt.messages[0].Content, prompt.finalSystem} {
				if !strings.HasSuffix(system, tc.line+"\n"+wantPastEventRule) {
					t.Errorf("prompt must end with %q followed by the past-event rules", tc.line)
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
							in.reference = responsePromptReference{catalogue: in.reference.catalogue}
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
							if !strings.HasSuffix(system, wantPastEventRule) {
								t.Error("the date and event rules must be at the end of the prompt")
							}
							if !strings.Contains(system, "unless the shopper excludes them or the past-event rule calls for [[!past: product_id]].") ||
								strings.Contains(system, "events that are over stay unmarked") {
								t.Error("the named-product rules must allow past citations")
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
	date := "- Today is " + today + " (UTC). Over: "
	for _, rule := range []string{date, wantPastEventRule, wantReadingRule, wantContradictionRule} {
		if got := strings.Count(system, rule); got != 1 {
			t.Errorf("prompt contains %d copies of %q, want 1", got, rule)
		}
	}
	if strings.Count(system, "- Today is ") != 1 || strings.Contains(strings.ReplaceAll(system, wantContradictionRule, ""), "agree") {
		t.Error("prompt has a duplicated date or asks the model to claim agreement")
	}
}

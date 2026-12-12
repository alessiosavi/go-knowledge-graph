package agent

import (
	"strings"
	"testing"
)

func TestMeaningSearchPromptUsesCurrentQuestionInAnswerMode(t *testing.T) {
	const question = "A dimmable desk lamp"
	s, stub := newAnswerTestServer(t, nil, 2, contentReply("Here is a lamp."), contentReply("Here is a lamp."))
	s.cfg.ProductText.Search = true
	if _, err := runTestStructuredAnswer(s, t.Context(), answerRequest{
		Question: question,
		Domain:   answerTestDomain,
		Context:  &AnswerContext{History: []HistoryTurn{{Role: "user", Text: "Find a garden hose."}}},
	}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Ask(t.Context(), AskRequest{Question: question, Domain: answerTestDomain}); err != nil {
		t.Fatal(err)
	}
	stub.srv.Close()
	if len(stub.requests) != 2 {
		t.Fatalf("provider received %d requests, want one for Answer and one for Ask", len(stub.requests))
	}
	const answerRule = `the current request copied word for word as the query`
	const askRule = "the user's message copied word for word as the query"
	for i, tc := range []struct{ mode, want, unexpected string }{
		{"Answer", answerRule, askRule},
		{"Ask", askRule, answerRule},
	} {
		prompt := requestMessages(t, stub.requests[i])[0]["content"].(string)
		if !strings.Contains(prompt, tc.want) || strings.Contains(prompt, tc.unexpected) {
			t.Errorf("%s meaning-search prompt must contain %q and omit %q", tc.mode, tc.want, tc.unexpected)
		}
	}
}

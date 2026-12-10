package agent

import (
	"bytes"
	"encoding/json"
	"regexp"
	"testing"
)

func TestAnswerV1WireSnapshot(t *testing.T) {
	s, stub := newAnswerHTTPServer(t, answerJourneyStore(), 1,
		toolCallReply("search-1", "search", lampSearch), contentReply("Try Lamp A [["+lampA+"]]."),
	)
	w := postAnswer(t, s, validAnswerQuestion)
	expectAnswerHTTP(t, w, 200, "", "")
	stub.srv.Close()
	var normalized bytes.Buffer
	if err := json.Indent(&normalized, w.Body.Bytes(), "", "  "); err != nil {
		t.Fatal(err)
	}
	wire := regexp.MustCompile(`("ms": )\d+`).ReplaceAll(normalized.Bytes(), []byte(`${1}0`))
	checkAskWireGolden(t, "answer-v1.golden.json", wire)
	checkAskProviderGolden(t, "answer-v1-provider-requests.golden.json", stub)
}

package agent

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"
)

// The v1 answer route has no instruction mode. TestAnswerV1PromptGolden
// separately pins both of its provider requests, including with history.
func TestConversationPromptGolden(t *testing.T) {
	const fixture = "testdata/conversation_prompts.sha256"
	const history = `,"context":{"history":[{"role":"user","text":"Keep the small lamp."},{"role":"assistant","text":"I will keep it."}]}`
	var got bytes.Buffer
	for _, mode := range []instructionsMode{instructionsAppend, instructionsReplace} {
		for _, tc := range []struct {
			name, fields string
		}{
			{name: "absent"},
			{name: "empty", fields: `,"context":{}`},
			{name: "empty-history", fields: `,"context":{"history":[]}`},
			{name: "empty-turn", fields: `,"context":{"history":[{"role":"user","text":""}]}`},
			{name: "blank-turn", fields: `,"context":{"history":[{"role":"user","text":" \t\n\u00a0"}]}`},
			{name: "screen-products-only", fields: `,"context":{"product_ids":["` + lampB + `"]}`},
			{name: "history", fields: history},
		} {
			t.Run(fmt.Sprintf("responses/%s/%s", mode, tc.name), func(t *testing.T) {
				s, stub := newAnswerHTTPServer(t, answerJourneyStore(), 1, toolCallReply("c1", "get_product", `{"id":"a"}`), contentReply("One lamp."))
				s.cfg.ProductText.Search = true
				checkResponse(t, postResponse(s, responseBody(`,"instructions":"Use short paragraphs.","instructions_mode":"`+string(mode)+`"`+tc.fields)))
				initial, final := callerPromptRequestDigests(t, stub)
				fmt.Fprintf(&got, "responses/%s/%s %x %x\n", mode, tc.name, initial, final)
			})
		}
		t.Run(fmt.Sprintf("ask/%s", mode), func(t *testing.T) {
			s, stub := newAnswerHTTPServer(t, answerJourneyStore(), 1, toolCallReply("c1", "get_product", `{"id":"a"}`), contentReply("One lamp."))
			s.cfg.ProductText.Search = true
			reply := postAsk(t, s.AskHandler(), instructionAskBody(t, "Use short paragraphs.", string(mode)))
			expectAnswerHTTP(t, reply, http.StatusOK, "", "")
			initial, final := callerPromptRequestDigests(t, stub)
			fmt.Fprintf(&got, "ask/%s %x %x\n", mode, initial, final)
		})
	}
	if t.Failed() {
		return
	}
	if *update {
		if err := os.WriteFile(fixture, got.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(fixture)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got.Bytes(), want) {
		t.Errorf("initial and final provider request digests differ\ngot:\n%swant:\n%s", got.Bytes(), want)
	}
}

func callerPromptRequestDigests(t *testing.T, stub *llmStub) ([32]byte, [32]byte) {
	t.Helper()
	stub.srv.Close()
	if len(stub.requestBodies) != 2 || len(stub.requests) != 2 {
		t.Fatalf("got %d provider requests, want initial and budget-final", len(stub.requestBodies))
	}
	var digests [2][32]byte
	for i, raw := range stub.requestBodies {
		system := requestMessages(t, stub.requests[i])[0]["content"].(string)
		tag := responseCallerTag.FindStringSubmatch(system)
		if len(tag) != 2 {
			t.Fatalf("provider turn %d has no caller nonce", i+1)
		}
		if strings.Contains(system, "Do not request more tools.") != (i == 1) {
			t.Fatalf("provider turn %d has the wrong budget-final rule", i+1)
		}
		// The nonce is random. Preserve every other byte of the request body.
		digests[i] = sha256.Sum256(bytes.ReplaceAll(raw, []byte(tag[1]), []byte("0000000000000000")))
	}
	return digests[0], digests[1]
}

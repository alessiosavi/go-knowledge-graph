package agent

import (
	"net/http"
	"reflect"
	"strings"
	"testing"
)

func TestRound3ReviewProductIDURLs(t *testing.T) {
	for _, tc := range []struct{ name, ref string }{
		{"https", "https://fixture.invalid/private/fixture-full-url"},
		{"network_path", "//fixture.invalid/private/fixture-network-path"},
		{"inline_data", "data:text/plain,fixture-inline-payload"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureAskLogs(t)
			s := newAskSummaryServer(t, 1, contentReply("A lamp.").body)
			rr := postResponse(s, responseBody(`,"context":{"product_ids":["shop.example:`+tc.ref+`"]}`))
			expectAnswerHTTP(t, rr, http.StatusOK, "", "")
			line := askSummary(t, logs.String(), rr.Header().Get(askIDHeaderTest))
			if got := line["context_product_ids"]; !reflect.DeepEqual(got, []any{"[redacted-id]"}) {
				t.Errorf("logged context ID = %v, want [redacted-id]", got)
			}
		})
	}
}

func TestRound3ReviewEstimatedCompletion(t *testing.T) {
	const reports = "data: {\"usage\":{\"prompt_tokens\":100,\"completion_tokens\":80}}\n\n" +
		"data: {\"usage\":{\"prompt_tokens\":100,\"completion_tokens\":160}}\n\n"
	content := strings.Repeat("lamp", 64)
	for _, tc := range []struct {
		name, output, usage, terminal, event string
	}{
		{"completed_control", content, reports, sseDone, "done"},
		{"provider_error", content, reports, sseError("fixture failure"), "error"},
		{"missing_done", content, reports, "", "error"},
		{"provider_error_without_usage", content + "!", "", sseError("fixture failure"), "error"},
		{"missing_done_without_usage", content + "!", "", "", "error"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureAskLogs(t)
			s := newAskSummaryServer(t, 1, sseContent(tc.output)+tc.usage+tc.terminal)
			rr := doReq(t, s.AskHandler(), http.MethodPost, "/v1/agent/ask", `{"question":"Find lamps."}`,
				map[string]string{"Accept": askSSE})
			events := parseSSE(t, rr.Body.String())
			if len(events) == 0 || rr.Code != http.StatusOK || events[len(events)-1].name != tc.event {
				t.Fatalf("HTTP %d, events: %v", rr.Code, events)
			}
			line := askSummary(t, logs.String(), rr.Header().Get(askIDHeaderTest))
			want := float64((len(tc.output) + 3) / 4)
			assertEstimatedSSEUsage(t, line["usage"].(map[string]any), want)
		})
	}
}

func assertEstimatedSSEUsage(t *testing.T, usage map[string]any, completion float64) {
	t.Helper()
	prompt, _ := usage["prompt"].(float64)
	if usage["estimated"] != true || prompt <= 0 || usage["completion"] != completion || usage["total"] != prompt+completion {
		t.Errorf("summary usage = %v, want estimated completion %.0f and total including completion", usage, completion)
	}
}

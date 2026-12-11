package agent

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
)

const plainFixtureID = "0123456789abcdef0123456789abcdef"

func TestPlainAnswerProjection(t *testing.T) {
	const url = "https://shop.example/guides/" + plainFixtureID + "-c12?q=shop.example:342"
	const code = "```json\n  {\"id\": \"" + plainFixtureID + "\", \"example\": \"[[keep]]\"}\n```"
	for _, tc := range []struct{ name, input, want string }{
		{"reported answer", "**MinutenSpray-classic** (`dentalica.com:4611686018427388053`)", "**MinutenSpray-classic**"},
		{"Italian punctuation", "È  disponibile (`other.example:ABC-7`) : sì [[alt:" + plainFixtureID + "]] , certo !", "È disponibile: sì, certo!"},
		{"bare ids", "Vedi ( " + plainFixtureID + "-c12 ) e shop.example:ABC-7, oppure `" + plainFixtureID + "` il manuale.", "Vedi e, oppure il manuale."},
		{"backticked marker", "Leggi la scheda (`[[shop.example:ABC-7]]`).", "Leggi la scheda."},
		{"url", "[Manuale](" + url + ") o `" + url + "`.", "[Manuale](" + url + ") o `" + url + "`."},
		{"host and URL punctuation", "Manuale: shop.example:8080/a?" + plainFixtureID + "#v; www.shop.example:123 su richiesta.", "Manuale: shop.example:8080/a?" + plainFixtureID + "#v; su richiesta."},
		{"code and JSON", "Esempio:\n\n" + code + "\n\n{\"ok\": true}", "Esempio:\n\n" + code + "\n\n{\"ok\": true}"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := answerResponse(tc.input, nil, 0).Answer; got != tc.want {
				t.Errorf("answer = %q, want %q", got, tc.want)
			}
			if got := answerResponse(tc.want, nil, 0).Answer; got != tc.want {
				t.Errorf("projecting again changed %q to %q", tc.want, got)
			}
			for i := range tc.input {
				var stream plainAnswerProjection
				first := stream.consume(tc.input[:i], false)
				last := stream.consume(tc.input[i:], false) + stream.consume("", true)
				if got := first + last; got != tc.want {
					t.Fatalf("split at byte %d gives %q, want %q", i, got, tc.want)
				}
			}
		})
	}
}

func TestPlainAnswerStreamReleasesLongSpans(t *testing.T) {
	var marker, inline, fenced plainAnswerProjection
	payload := strings.Repeat("sample ", 40)
	if got := marker.consume("[["+payload, false); got != "" || len(marker.pending) >= 160 {
		t.Errorf("marker produced %q and held %d bytes", got, len(marker.pending))
	}
	if got := marker.consume("]] Completed.", true); strings.TrimSpace(got) != "Completed." {
		t.Errorf("text after a long marker = %q", got)
	}
	if got := inline.consume("`"+payload, false); got == "" || len(inline.pending) >= 160 {
		t.Errorf("unclosed code span failed to release buffered text")
	}
	const opener = "```json\n"
	if got := fenced.consume(opener+payload, false); got != opener+payload {
		t.Errorf("code block buffered or altered content before a newline")
	}
	const tail = plainFixtureID + "\n```\n"
	if got := fenced.consume(tail, true); got != tail {
		t.Errorf("code block altered its closing fragment: %q", got)
	}
}

func TestPlainAskStreamProjectionAndLabels(t *testing.T) {
	cfg := enabledCfg("https://model.example")
	cfg.Agent.Stream = true
	cfg.Agent.MaxCallsPerStep = 1
	s := NewServer(cfg, nil, nil)
	turns := []string{
		strings.Join([]string{sseTool(0, "c1", "get_product", `{"id":"test"}`), sseTool(1, "c2", "get_chunks", `{"ids":["test"]}`), sseFinish("tool_calls"), sseDone}, ""),
		strings.Join([]string{
			sseContent("**MinutenSpray-classic** ["), sseContent("[dentalica.com:4611686018427388053]"), sseContent("] (`dentalica."),
			sseContent("com:4611686018427388053`) , vedi " + plainFixtureID[:16]), sseContent(plainFixtureID[16:] + "-c"), sseContent("2 il manuale."),
			sseFinish("stop"), sseDone,
		}, ""),
	}
	s.llm.http.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) {
		if len(turns) == 0 {
			t.Error("unexpected model request")
			return &http.Response{StatusCode: 500, Body: io.NopCloser(strings.NewReader(""))}, nil
		}
		body := turns[0]
		turns = turns[1:]
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	var deltas strings.Builder
	var done AskResponse
	type streamedTool struct {
		Name, Label string
		Arguments   json.RawMessage
	}
	var tools []streamedTool
	for _, event := range parseSSE(t, postStream(t, s.StreamHandler(), "Read the product").Body.String()) {
		switch event.name {
		case "tool":
			var payload streamedTool
			if err := json.Unmarshal([]byte(event.data), &payload); err != nil {
				t.Fatal(err)
			}
			tools = append(tools, payload)
		case "delta":
			var payload struct{ Text string }
			if err := json.Unmarshal([]byte(event.data), &payload); err != nil {
				t.Fatal(err)
			}
			deltas.WriteString(payload.Text)
		case "done":
			if err := json.Unmarshal([]byte(event.data), &done); err != nil {
				t.Fatal(err)
			}
		default:
			t.Errorf("unexpected event: %+v", event)
		}
	}
	if len(tools) != 2 || tools[0].Name != "get_product" || tools[0].Label != "Reading a product" || string(tools[0].Arguments) != `{"id":"test"}` || tools[1].Label != "Skipped (limit reached)" {
		t.Errorf("tool events = %+v", tools)
	}
	const want = "**MinutenSpray-classic**, vedi il manuale."
	if deltas.String() != want || done.Answer != want || done.AnswerHTML != "<p><strong>MinutenSpray-classic</strong>, vedi il manuale.</p>\n" {
		t.Errorf("deltas = %q, done answer = %q, HTML = %q", deltas.String(), done.Answer, done.AnswerHTML)
	}
}

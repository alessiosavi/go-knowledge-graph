package agent

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/alessiosavi/go-knowledge-graph/internal/config"
	"github.com/alessiosavi/go-knowledge-graph/internal/conversation"
)

func TestRound2CredentialCoverage(t *testing.T) {
	for _, tc := range []struct {
		name, url, token string
	}{
		{"nested URL", "https://outer.invalid/?redirect=https://user:fixture-nested-password@inner.invalid/private", "fixture-nested-password"},
		{"encoded nested URL", "https://outer.invalid/?redirect=https%3A%2F%2Finner.invalid%2Fprivate%3FKeY%3Dfixture-encoded-key", "fixture-encoded-key"},
		{"mixed-case key", "https://fixture.invalid/?KEY=fixture-case-secret&sku=12", "fixture-case-secret"},
		{"plain URL control", "https://user:fixture-basic-secret@fixture.invalid/private?sku=12", "fixture-basic-secret"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureAskLogs(t)
			s := newAskSummaryServer(t, 1, contentReply("See <"+tc.url+">.").body)
			s.cfg.Server.APIKey = "fixture-review-bearer"
			body := responseBody(`,"context":{"product_ids":["shop.example:` + tc.url + `"],"history":[{"role":"user","text":"` + tc.url + `"}]}`)
			rr := doReq(t, responseStateHTTP(s), http.MethodPost, responseTestPath, body,
				map[string]string{"Authorization": "Bearer " + s.cfg.Server.APIKey})
			expectAnswerHTTP(t, rr, http.StatusOK, "", "")
			if !strings.Contains(rr.Body.String(), tc.token) {
				t.Fatal("echo fixture did not reach the public reply")
			}
			line := askSummary(t, logs.String(), rr.Header().Get(askIDHeaderTest))
			ids := line["context_product_ids"].([]any)
			if len(ids) != 1 {
				t.Fatalf("context fixture missing from summary: %v", ids)
			}
			if ids[0] != "[redacted-id]" {
				t.Error("summary did not replace the context product ID with the redaction marker")
			}
			if strings.Contains(line["answer"].(string), tc.token) {
				t.Error("summary preserved the URL credential in the history echo")
			}
		})
	}
}

func TestRound2BenignMarkdown(t *testing.T) {
	logs := captureAskLogs(t)
	const question = "Read [the documentation](https://fixture.invalid/doc)—100% free."
	s := newAskSummaryServer(t, 1, contentReply("A lamp.").body)
	body, err := json.Marshal(AskRequest{Question: question})
	if err != nil {
		t.Fatal(err)
	}
	rr := postAsk(t, s.AskHandler(), string(body))
	expectAnswerHTTP(t, rr, http.StatusOK, "", "")
	line := askSummary(t, logs.String(), rr.Header().Get(askIDHeaderTest))
	wantLogFields(t, line, map[string]any{"question": question})
}

func TestRound2SSERejectedFrameUsage(t *testing.T) {
	const measured = "data: {\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":2}}\n\n"
	const rejected = "data: {\"choices\":true,\"usage\":{\"prompt_tokens\":20,\"completion_tokens\":2}}\n\n"
	for _, tc := range []struct {
		name, frames string
		want         float64
	}{
		{"valid report then type error", measured + rejected, 12},
		{"type error with usage member", rejected, 0},
		{"valid report then error control", measured + sseError("fixture failure"), 12},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureAskLogs(t)
			s := newAskSummaryServer(t, 1, sseContent("A lamp.")+tc.frames)
			rr := doReq(t, s.AskHandler(), http.MethodPost, "/v1/agent/ask", `{"question":"Find lamps."}`,
				map[string]string{"Accept": askSSE})
			events := parseSSE(t, rr.Body.String())
			if rr.Code != 200 || events[len(events)-1].name != "error" {
				t.Fatalf("HTTP %d, events: %v", rr.Code, events)
			}
			line := askSummary(t, logs.String(), rr.Header().Get(askIDHeaderTest))
			usage := line["usage"].(map[string]any)
			if usage["total"] != tc.want || usage["estimated"] != false {
				t.Errorf("summary usage = %v, want total %.0f and estimated false", usage, tc.want)
			}
		})
	}
}

func TestRound2ProviderAndReplyParity(t *testing.T) {
	captureAskLogs(t)
	const id = "shop.example:https://user:fixture-id-secret@fixture.invalid/private?api_key=fixture-key&sku=12"
	const history = "https://user:fixture-echo-secret@fixture.invalid/private"
	body := responseBody(`,"context":{"product_ids":["` + id + `"],"history":[{"role":"user","text":"` + history + `"}]},"include":["usage"]`)
	run := func(mode string) ([]byte, map[string]json.RawMessage) {
		t.Helper()
		s := newAskSummaryServer(t, 1, withResponseUsage(contentReply("See <"+history+">."), `{"prompt_tokens":20,"completion_tokens":3}`).body)
		s.cfg.Agent.Log = mode
		var sent []byte
		transport := s.llm.http.Transport
		s.llm.http.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if sent != nil {
				t.Error("unexpected second provider call")
			}
			data, err := io.ReadAll(r.Body)
			if err != nil {
				return nil, err
			}
			sent = data
			r.Body = io.NopCloser(bytes.NewReader(sent))
			return transport.RoundTrip(r)
		})
		rr := postResponse(s, body)
		expectAnswerHTTP(t, rr, http.StatusOK, "", "")
		var response map[string]json.RawMessage
		if err := json.Unmarshal(rr.Body.Bytes(), &response); err != nil {
			t.Fatal(err)
		}
		for _, field := range []string{"id", "conversation_id", "created_at"} {
			delete(response, field)
		}
		if !bytes.Contains(response["output_text"], []byte(history)) || !bytes.Contains(sent, []byte(history)) {
			t.Fatal("the test did not preserve the history URL through both boundaries")
		}
		return sent, response
	}
	with, withReply := run(config.AgentLogCalls)
	without, withoutReply := run(config.AgentLogOff)
	if !bytes.Equal(with, without) {
		t.Error("calls logging changed exact provider request body bytes")
	}
	if !reflect.DeepEqual(withReply, withoutReply) {
		t.Error("calls logging changed reply fields")
	}
}

func TestRound2StoredGETWriteDeadline(t *testing.T) {
	logs := captureAskLogs(t)
	s := newAskSummaryServer(t, 1, contentReply("A lamp.").body)
	s.SetConversationStore(conversation.NewMemory(conversation.MemoryOptions{}))
	h := responseStateHTTP(s)
	created := doReq(t, h, http.MethodPost, responseTestPath, validResponseInput, nil)
	id := responseID(t, checkResponse(t, created))
	w := &failingStreamWriter{ResponseRecorder: httptest.NewRecorder(), failWriteAt: 1}
	req := httptest.NewRequest(http.MethodGet, responseTestPath+"/"+id, nil)
	h.ServeHTTP(w, req)
	if w.Code != http.StatusOK || w.writes != 1 {
		t.Fatalf("GET before writer failure: status %d, writes %d", w.Code, w.writes)
	}
	line := askSummary(t, logs.String(), w.Header().Get(askIDHeaderTest))
	wantLogFields(t, line, map[string]any{"kind": "get", "outcome": "client_write_error", "failure_class": "client_write_error"})
}

func TestRound2DuplicateSSEUsage(t *testing.T) {
	const frames = "data: {\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":2},\"usage\":{\"prompt_tokens\":20,\"completion_tokens\":2}}\n\n"
	for _, tc := range []struct {
		name, usage, terminal, event string
		estimated                    bool
	}{
		{"complete", frames, sseDone, "done", true},
		{"terminal error", frames, sseError("fixture failure"), "error", true},
		{"absent usage", "", sseError("fixture failure"), "error", false},
		{"null usage", "data: {\"usage\":null}\n\n", sseError("fixture failure"), "error", false},
		{"single incomplete report", "data: {\"usage\":{\"prompt_tokens\":10}}\n\n", sseError("fixture failure"), "error", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureAskLogs(t)
			s := newAskSummaryServer(t, 1, sseContent("A lamp.")+tc.usage+tc.terminal)
			rr := doReq(t, s.AskHandler(), http.MethodPost, "/v1/agent/ask", `{"question":"Find lamps."}`,
				map[string]string{"Accept": askSSE})
			events := parseSSE(t, rr.Body.String())
			if rr.Code != 200 || events[len(events)-1].name != tc.event {
				t.Fatalf("HTTP %d, events: %v", rr.Code, events)
			}
			line := askSummary(t, logs.String(), rr.Header().Get(askIDHeaderTest))
			usage := line["usage"].(map[string]any)
			total := usage["total"].(float64)
			if usage["estimated"] != tc.estimated || (total > 0) != tc.estimated {
				t.Errorf("summary usage = %v, want estimated and positive total both %t", usage, tc.estimated)
			}
		})
	}
}

func TestRound2LegacyAlternatives(t *testing.T) {
	logs := captureAskLogs(t)
	search := toolCallReply("c1", "search", lampSearch).body
	final := contentReply("An alternative [[!alt:" + lampA + "]].").body
	s := newAskSummaryServer(t, 2, search, final)
	rr := postAnswer(t, s, validAnswerQuestion)
	expectAnswerHTTP(t, rr, http.StatusOK, "", "")
	var out AnswerResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if len(out.Products) != 0 || len(out.Alternatives) != 1 || out.Alternatives[0].ProductID != lampA {
		t.Fatalf("unexpected returned products or alternatives: %v, %v", out.Products, out.Alternatives)
	}
	line := askSummary(t, logs.String(), rr.Header().Get(askIDHeaderTest))
	if !reflect.DeepEqual(line["cards"], []any{}) || !reflect.DeepEqual(line["alternatives"], []any{lampA}) {
		t.Errorf("summary cards = %v, alternatives = %v", line["cards"], line["alternatives"])
	}
}

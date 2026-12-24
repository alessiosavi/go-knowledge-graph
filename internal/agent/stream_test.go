package agent

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/alessiosavi/go-knowledge-graph/internal/api"
	"github.com/alessiosavi/go-knowledge-graph/internal/config"
	"github.com/alessiosavi/go-knowledge-graph/internal/obs"
)

// sseEvent is one parsed event of an SSE response body.
type sseEvent struct{ name, data string }

// parseSSE splits an SSE body into events; ": ping" comments surface as
// name "comment".
func parseSSE(t *testing.T, body string) []sseEvent {
	t.Helper()
	var events []sseEvent
	for _, block := range strings.Split(body, "\n\n") {
		block = strings.TrimSpace(block)
		if block == "" {
			continue
		}
		var ev sseEvent
		for _, line := range strings.Split(block, "\n") {
			switch {
			case strings.HasPrefix(line, ":"):
				ev.name = "comment"
				ev.data = strings.TrimSpace(strings.TrimPrefix(line, ":"))
			case strings.HasPrefix(line, "event:"):
				ev.name = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
			case strings.HasPrefix(line, "data:"):
				ev.data = strings.TrimSpace(strings.TrimPrefix(line, "data:"))
			}
		}
		events = append(events, ev)
	}
	return events
}

func postStream(t *testing.T, h http.Handler, question string) *httptest.ResponseRecorder {
	t.Helper()
	body, _ := json.Marshal(map[string]string{"question": question})
	return doReq(t, h, http.MethodPost, "/v1/agent/ask", string(body), map[string]string{"Content-Type": "application/json", "Accept": askSSE})
}

// TestStreamHandlerFramingAndDone drives one full ask through the stream
// handler: the opening status, an executed tool, one final answer delta,
// and the authoritative done payload.
func TestStreamHandlerFramingAndDone(t *testing.T) {
	forAskViews(t, testStreamHandlerFramingAndDone)
}

func testStreamHandlerFramingAndDone(t *testing.T, view bool) {
	fx := newAgentFixture(t)
	stub := newLLMStub(t)
	stub.withStream(
		sseTool(0, "c1", "search", fmt.Sprintf(`{"query":%q}`, fx.token)),
		sseFinish("tool_calls"),
		sseDone,
	)
	stub.withStream(sseContent("done "), sseContent("answer"), sseFinish("stop"), sseDone)
	s := askServer(t, fx, stub.srv.URL, func(cfg *config.Config) { cfg.Agent.Stream, cfg.Agent.AskView = true, view })

	rr := postStream(t, s.AskHandler(), "who is Ada "+fx.token+"?")
	if rr.Code != http.StatusOK {
		t.Fatalf("code = %d, want 200; body %s", rr.Code, rr.Body.String())
	}
	if ct := rr.Header().Get("Content-Type"); ct != "text/event-stream" {
		t.Errorf("Content-Type = %q, want text/event-stream", ct)
	}
	if got := rr.Header().Get("X-Accel-Buffering"); got != "no" {
		t.Errorf("X-Accel-Buffering = %q, want no", got)
	}

	events := parseSSE(t, strings.TrimPrefix(rr.Body.String(), ": connected\n\n"))
	if len(events) == 0 || events[0] != (sseEvent{name: "status", data: `{"label":"Working"}`}) {
		t.Fatalf("events = %+v, want opening Working status", events)
	}
	var toolEvent, doneEvent *sseEvent
	var deltas []string
	toolIdx, firstDeltaIdx, doneIdx := -1, -1, -1
	for i := range events {
		switch events[i].name {
		case "tool":
			if toolIdx == -1 {
				toolIdx = i
			}
			toolEvent = &events[i]
		case "delta":
			if firstDeltaIdx == -1 {
				firstDeltaIdx = i
			}
			var payload struct {
				Text string `json:"text"`
			}
			if err := json.Unmarshal([]byte(events[i].data), &payload); err != nil {
				t.Errorf("delta payload %q: %v", events[i].data, err)
			}
			deltas = append(deltas, payload.Text)
		case "done":
			doneIdx = i
			doneEvent = &events[i]
		}
	}
	if !(toolIdx >= 0 && firstDeltaIdx >= 0 && doneIdx >= 0 && toolIdx < firstDeltaIdx && firstDeltaIdx < doneIdx) {
		t.Errorf("event order tool=%d first-delta=%d done=%d, want tool < delta < done", toolIdx, firstDeltaIdx, doneIdx)
	}
	if toolEvent == nil {
		t.Fatalf("no tool event in %+v", events)
	}
	var toolPayload struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if err := json.Unmarshal([]byte(toolEvent.data), &toolPayload); err != nil {
		t.Fatalf("tool payload %q: %v", toolEvent.data, err)
	}
	if toolPayload.Name != "search" || !strings.Contains(string(toolPayload.Arguments), fx.token) {
		t.Errorf("tool event = %s, want the search call with the fixture query", toolEvent.data)
	}
	if len(deltas) != 1 || deltas[0] != "done answer" {
		t.Errorf("deltas = %q, want one final delta", deltas)
	}
	if doneEvent == nil {
		t.Fatalf("no done event in %+v", events)
	}
	var resp AskResponse
	if err := json.Unmarshal([]byte(doneEvent.data), &resp); err != nil {
		t.Fatalf("done payload %q: %v", doneEvent.data, err)
	}
	if resp.AnswerHTML != "<p>done answer</p>\n" || resp.Answer != "done answer" || resp.Steps != 1 || len(resp.Evidence) != 1 || resp.Evidence[0].Tool != "search" {
		t.Errorf("done payload = %+v, want the authoritative answer with one search evidence", resp)
	}
}

func TestStreamHandlerDisabled(t *testing.T) {
	forAskViews(t, testStreamHandlerDisabled)
}

func testStreamHandlerDisabled(t *testing.T, view bool) {
	s := NewServer(config.Config{}, nil, nil)
	s.cfg.Agent.AskView = view
	rr := postStream(t, s.AskHandler(), "anything")
	if rr.Code != http.StatusNotImplemented {
		t.Fatalf("code = %d, want 501", rr.Code)
	}
	if ct := rr.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Errorf("Content-Type = %q, want JSON (no SSE on a disabled agent)", ct)
	}
	var body struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil || body.Error != "agent_disabled" {
		t.Errorf("body = %s, want error agent_disabled", rr.Body.String())
	}
}

func TestStreamHandlerInvalidQuestion(t *testing.T) {
	forAskViews(t, testStreamHandlerInvalidQuestion)
}

func testStreamHandlerInvalidQuestion(t *testing.T, view bool) {
	s := NewServer(enabledCfg("http://127.0.0.1:1"), nil, nil)
	s.cfg.Agent.AskView = view
	rr := doReq(t, s.streamHandler(), http.MethodPost, "/v1/agent/ask", `{}`, map[string]string{"Content-Type": "application/json", "Accept": askSSE})
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("code = %d, want 400", rr.Code)
	}
	if ct := rr.Header().Get("Content-Type"); strings.HasPrefix(ct, "text/event-stream") {
		t.Errorf("Content-Type = %q, never SSE for an invalid body", ct)
	}
	if !strings.Contains(rr.Body.String(), "invalid_request") {
		t.Errorf("body = %s, want invalid_request", rr.Body.String())
	}
}

func TestStreamHandlerTimeout(t *testing.T) {
	forAskViews(t, testStreamHandlerTimeout)
}

func testStreamHandlerTimeout(t *testing.T, view bool) {
	release := make(chan struct{})
	slow := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(slow.Close)
	cfg := enabledCfg(slow.URL)
	cfg.Agent.TimeoutS = 1
	cfg.Agent.Stream = true
	s := NewServer(cfg, nil, nil)
	s.cfg.Agent.AskView = view
	s.llm.backoff = nil

	start := time.Now()
	rr := postStream(t, s.AskHandler(), "hang?")
	elapsed := time.Since(start)
	close(release)

	if rr.Code != http.StatusOK {
		t.Fatalf("code = %d, want 200 (SSE headers precede the error)", rr.Code)
	}
	events := parseSSE(t, strings.TrimPrefix(rr.Body.String(), ": connected\n\n"))
	if len(events) == 0 {
		t.Fatalf("no SSE events in %q", rr.Body.String())
	}
	last := events[len(events)-1]
	if last.name != "error" || !strings.Contains(last.data, "agent_timeout") {
		t.Errorf("last event = %+v, want error agent_timeout", last)
	}
	if elapsed > 2500*time.Millisecond {
		t.Errorf("stream handler took %v, want it bounded by the 1s timeout", elapsed)
	}
}

func TestStreamHandlerProviderError(t *testing.T) {
	forAskViews(t, testStreamHandlerProviderError)
}

func testStreamHandlerProviderError(t *testing.T, view bool) {
	stub := newLLMStub(t).withStreamStatus(http.StatusInternalServerError, `{"error":{"message":"boom"}}`)
	cfg := enabledCfg(stub.srv.URL)
	cfg.Agent.Stream = true
	s := NewServer(cfg, nil, nil)
	s.cfg.Agent.AskView = view
	s.llm.backoff = nil

	rr := postStream(t, s.AskHandler(), "anything")
	events := parseSSE(t, strings.TrimPrefix(rr.Body.String(), ": connected\n\n"))
	if len(events) == 0 {
		t.Fatalf("no SSE events in %q", rr.Body.String())
	}
	last := events[len(events)-1]
	if last.name != "error" || !strings.Contains(last.data, "agent_error") || !strings.Contains(last.data, "provider") {
		t.Errorf("last event = %+v, want the classified agent_error", last)
	}
	if strings.Contains(last.data, stub.srv.URL) || strings.Contains(last.data, "sekret-key") {
		t.Errorf("error event leaks endpoint/key: %s", last.data)
	}
}

func TestStreamHandlerProviderErrorsRedactAPIKey(t *testing.T) {
	forAskViews(t, testStreamHandlerProviderErrorsRedactAPIKey)
}

func testStreamHandlerProviderErrorsRedactAPIKey(t *testing.T, view bool) {
	const keyPrefix = "fake-stream-key"
	const key = keyPrefix + "<suffix>"
	const escapedKey = keyPrefix + `\u003csuffix\u003e`
	diagnostic := "rejected " + key + " " + escapedKey
	// The third echo crosses the 200-byte preview boundary on both paths.
	longDiagnostic := diagnostic + strings.Repeat(" ", 112) + escapedKey
	transportErr := errors.New(diagnostic)

	for _, tc := range []struct {
		name                 string
		status               int
		body                 io.Reader
		wantDetail           string
		wantClientRedactions int
		wantLogRedactions    int
	}{
		{"HTTP error body", http.StatusUnauthorized, strings.NewReader(`{"error":"` + longDiagnostic + `"}`), "HTTP 401", 3, 3},
		{"SSE error chunk", http.StatusOK, strings.NewReader(sseError(longDiagnostic)), "HTTP 502", 3, 3},
		{"request failure", 0, nil, "provider is unreachable", 0, 2},
		{"read failure", http.StatusOK, iotest.ErrReader(transportErr), "provider is unreachable", 0, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var logs bytes.Buffer
			previous := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
			t.Cleanup(func() { slog.SetDefault(previous) })

			cfg := enabledCfg("http://provider.invalid")
			cfg.Agent.APIKey = key
			cfg.Agent.Stream = true
			s := NewServer(cfg, nil, nil)
			s.cfg.Agent.AskView = view
			s.llm.backoff = nil
			s.llm.http.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) {
				if tc.body == nil {
					return nil, transportErr
				}
				return &http.Response{StatusCode: tc.status, Body: io.NopCloser(tc.body)}, nil
			})

			rr := postStream(t, s.AskHandler(), "anything")
			events := parseSSE(t, strings.TrimPrefix(rr.Body.String(), ": connected\n\n"))
			if len(events) != 2 || events[0].name != "status" || events[1].name != "error" {
				t.Fatalf("got %d SSE events, want status then error", len(events))
			}
			var payload errorBody
			if err := json.Unmarshal([]byte(events[1].data), &payload); err != nil {
				t.Fatal("could not decode the SSE error payload")
			}
			if payload.Error != "agent_error" || !strings.Contains(payload.Detail, tc.wantDetail) {
				t.Errorf("client error must include agent_error and %q", tc.wantDetail)
			}
			if strings.Contains(payload.Detail, keyPrefix) || strings.Count(payload.Detail, "[redacted]") != tc.wantClientRedactions {
				t.Errorf("client payload must contain %d redactions and no credential", tc.wantClientRedactions)
			}
			if got := logs.String(); strings.Contains(got, keyPrefix) || strings.Count(got, "[redacted]") != tc.wantLogRedactions {
				t.Errorf("server log must contain %d redactions and no credential", tc.wantLogRedactions)
			}
		})
	}
}

func TestStreamHandlerRedactsJSONNormalizedAPIKey(t *testing.T) {
	forAskViews(t, testStreamHandlerRedactsJSONNormalizedAPIKey)
}

func testStreamHandlerRedactsJSONNormalizedAPIKey(t *testing.T, view bool) {
	const key = "fixture-prefix\xff\xfefixture-suffix"
	encoded, err := json.Marshal(map[string]string{"error": "denied " + key})
	if err != nil {
		t.Fatal(err)
	}
	cfg := enabledCfg("https://provider.invalid")
	cfg.Agent.APIKey = key
	cfg.Agent.Stream = true
	s := NewServer(cfg, nil, nil)
	s.cfg.Agent.AskView = view
	s.llm.http.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.Header.Get("Authorization") != "Bearer "+key {
			t.Error("request did not carry the fixture API key")
		}
		return &http.Response{
			StatusCode: http.StatusUnauthorized,
			Body:       io.NopCloser(bytes.NewReader(encoded)),
		}, nil
	})
	rr := postStream(t, s.AskHandler(), "anything")
	events := parseSSE(t, strings.TrimPrefix(rr.Body.String(), ": connected\n\n"))
	if len(events) != 2 || events[0].name != "status" || events[1].name != "error" {
		t.Fatalf("got %d SSE events, want status then error", len(events))
	}
	var payload errorBody
	if err := json.Unmarshal([]byte(events[1].data), &payload); err != nil {
		t.Fatal(err)
	}
	const want = `the agent provider rejected the request (HTTP 401): {"error":"denied [redacted]"}`
	if payload.Error != "agent_error" || payload.Detail != want {
		t.Errorf("error = %+v, want agent_error with detail %q", payload, want)
	}
}

func TestStreamHandlerStreamFlagOff(t *testing.T) {
	forAskViews(t, testStreamHandlerStreamFlagOff)
}

func testStreamHandlerStreamFlagOff(t *testing.T, view bool) {
	fx := newAgentFixture(t)
	stub := newLLMStub(t,
		toolCallReply("c1", "search", fmt.Sprintf(`{"query":%q}`, fx.token)),
		contentReply("plain answer"),
	)
	s := askServer(t, fx, stub.srv.URL, func(cfg *config.Config) { cfg.Agent.AskView = view })

	rr := postStream(t, s.AskHandler(), "q "+fx.token)
	events := parseSSE(t, strings.TrimPrefix(rr.Body.String(), ": connected\n\n"))
	if len(events) != 4 || events[0].name != "status" || events[1].name != "tool" || events[2].name != "delta" || events[3].name != "done" {
		t.Fatalf("events = %+v, want status, tool, delta, done with provider streaming off", events)
	}
	var delta struct{ Text string }
	if err := json.Unmarshal([]byte(events[2].data), &delta); err != nil || delta.Text != "plain answer" {
		t.Fatalf("delta = %+v, err = %v, want plain answer", delta, err)
	}
	var resp AskResponse
	if err := json.Unmarshal([]byte(events[3].data), &resp); err != nil {
		t.Fatalf("done payload %q: %v", events[3].data, err)
	}
	if resp.Answer != "plain answer" {
		t.Errorf("done answer = %q, want the non-streamed reply", resp.Answer)
	}
}

func TestStreamHandlerMaxTurns(t *testing.T) {
	forAskViews(t, testStreamHandlerMaxTurns)
}

func testStreamHandlerMaxTurns(t *testing.T, view bool) {
	for _, tc := range []struct {
		name         string
		final        []string
		wantAnswer   string
		wantHTML     string
		wantRequests int
	}{
		{
			name:         "final answer",
			final:        []string{sseContent("## Budget answer\n\n"), sseContent("**Gathered evidence.**"), sseFinish("stop"), sseDone},
			wantAnswer:   "## Budget answer\n\n**Gathered evidence.**",
			wantHTML:     "<h2>Budget answer</h2>\n<p><strong>Gathered evidence.</strong></p>\n",
			wantRequests: 3,
		},
		{
			name:         "empty final stream",
			final:        []string{sseFinish("stop"), sseDone},
			wantAnswer:   NoAnswerText,
			wantHTML:     "<p>I could not reach a final answer within the step budget; the evidence below lists what the tools returned.</p>\n",
			wantRequests: 4, // The empty stream is retried once non-streamed.
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fx := newAgentFixture(t)
			// Keep the empty stream's non-streamed retry empty too, rather
			// than accepting the stub's default "ok" answer.
			stub := newLLMStub(t, contentReply(""))
			for i := 0; i < 2; i++ {
				stub.withStream(
					sseTool(0, fmt.Sprintf("c%d", i), "search", fmt.Sprintf(`{"query":%q}`, fx.token)),
					sseFinish("tool_calls"),
					sseDone,
				)
			}
			stub.withStream(tc.final...)
			s := askServer(t, fx, stub.srv.URL, func(cfg *config.Config) {
				cfg.Agent.Stream = true
				cfg.Agent.MaxSteps = 2
				cfg.Agent.AskView = view
			})

			rr := postStream(t, s.AskHandler(), "loop forever?")
			if rr.Code != http.StatusOK {
				t.Fatalf("code = %d, want 200; body %s", rr.Code, rr.Body.String())
			}
			events := parseSSE(t, strings.TrimPrefix(rr.Body.String(), ": connected\n\n"))
			if len(events) == 0 {
				t.Fatalf("no SSE events in %q", rr.Body.String())
			}
			var deltas []string
			doneCount := 0
			for _, ev := range events {
				switch ev.name {
				case "delta":
					var payload struct {
						Text string `json:"text"`
					}
					if err := json.Unmarshal([]byte(ev.data), &payload); err != nil {
						t.Fatalf("delta payload %q: %v", ev.data, err)
					}
					deltas = append(deltas, payload.Text)
				case "done":
					doneCount++
				case "error":
					t.Errorf("unexpected error event: %s", ev.data)
				}
			}
			if len(deltas) != 1 || deltas[0] != tc.wantAnswer {
				t.Errorf("deltas = %q, want one delta with %q", deltas, tc.wantAnswer)
			}
			last := events[len(events)-1]
			if last.name != "done" || doneCount != 1 {
				t.Fatalf("last event = %+v, done count = %d, want one terminal done after the step budget", last, doneCount)
			}
			var resp AskResponse
			if err := json.Unmarshal([]byte(last.data), &resp); err != nil {
				t.Fatalf("done payload %q: %v", last.data, err)
			}
			if resp.Answer != tc.wantAnswer || resp.AnswerHTML != tc.wantHTML || resp.Steps != 2 || len(resp.Evidence) != 2 {
				t.Errorf("done payload = %+v, want answer %q, HTML %q, steps 2 and two tool results", resp, tc.wantAnswer, tc.wantHTML)
			}
			if len(stub.requests) != tc.wantRequests {
				t.Fatalf("chat calls = %d, want %d", len(stub.requests), tc.wantRequests)
			}
			if stub.requests[2]["stream"] != true {
				t.Errorf("final request stream = %v, want true", stub.requests[2]["stream"])
			}
			for i, req := range stub.requests[2:] {
				if _, ok := req["tools"]; ok {
					t.Errorf("final request[%d] must not send tools: %v", i+2, req)
				}
				if _, ok := req["tool_choice"]; ok {
					t.Errorf("final request[%d] must not send tool_choice: %v", i+2, req)
				}
			}
		})
	}
}

type streamAskLogSink chan []byte

func (sink streamAskLogSink) Write(data []byte) (int, error) {
	if bytes.Contains(data, []byte(`"msg":"agent ask"`)) {
		select {
		case sink <- bytes.Clone(data):
		default:
			return 0, errors.New("stream ask log sink is full")
		}
	}
	return len(data), nil
}

type failingStreamWriter struct {
	*httptest.ResponseRecorder
	failWriteAt int
	failFlushAt int
	writes      int
	flushes     int
}

func (w *failingStreamWriter) Write(p []byte) (int, error) {
	w.writes++
	if w.writes == w.failWriteAt {
		return 0, context.DeadlineExceeded
	}
	return w.ResponseRecorder.Write(p)
}

func (w *failingStreamWriter) FlushError() error {
	w.flushes++
	if w.flushes == w.failFlushAt {
		return errors.New("fixture client flush failure")
	}
	w.ResponseRecorder.Flush()
	return nil
}

func TestStreamHandlerLiveClientWriteError(t *testing.T) {
	forAskViews(t, testStreamHandlerLiveClientWriteError)
}

func testStreamHandlerLiveClientWriteError(t *testing.T, view bool) {
	for _, tc := range []struct {
		name        string
		failWriteAt int
		failFlushAt int
		wantFlushes int
	}{
		{"status_write", 2, 0, 1},
		{"delta_write", 3, 0, 2},
		{"initial_flush", 0, 1, 1},
		{"status_flush", 0, 2, 2},
		{"delta_flush", 0, 3, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureAskLogs(t)
			stub := newLLMStub(t, contentReply("Finished."))
			s := NewServer(enabledCfg(stub.srv.URL), nil, nil)
			s.cfg.Agent.AskView = view
			w := &failingStreamWriter{ResponseRecorder: httptest.NewRecorder(), failWriteAt: tc.failWriteAt, failFlushAt: tc.failFlushAt}
			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/agent/ask", strings.NewReader(`{"question":"Find lamps."}`))
			h := obs.RequestLogger(obs.LogTo(io.Discard))(s.streamHandler())
			h.ServeHTTP(w, req)
			if req.Context().Err() != nil || w.Code != http.StatusOK {
				t.Fatalf("request context = %v, status = %d", req.Context().Err(), w.Code)
			}
			if w.flushes != tc.wantFlushes {
				t.Errorf("flush attempts = %d, want %d", w.flushes, tc.wantFlushes)
			}
			records := logRecords(t, logs.String(), "agent ask")
			if len(records) != 1 {
				t.Fatalf("ask lines = %d, want 1", len(records))
			}
			wantLogFields(t, records[0], map[string]any{
				"ask_id": w.Header().Get(askIDHeaderTest), "route": "ask", "outcome": "client_write_error",
			})
		})
	}
}

// cancelOnDoneWriter cancels the request when the terminal frame is buffered,
// as when the client disconnects just before the answer is delivered.
type cancelOnDoneWriter struct {
	*httptest.ResponseRecorder
	cancel context.CancelFunc
}

func (w *cancelOnDoneWriter) Write(p []byte) (int, error) {
	if bytes.HasPrefix(p, []byte("event: done\n")) {
		w.cancel()
	}
	return w.ResponseRecorder.Write(p)
}

func TestStreamHandlerCanceledBeforeDoneIsNotAnswered(t *testing.T) {
	forAskViews(t, testStreamHandlerCanceledBeforeDoneIsNotAnswered)
}

func testStreamHandlerCanceledBeforeDoneIsNotAnswered(t *testing.T, view bool) {
	logs := captureAskLogs(t)
	stub := newLLMStub(t, contentReply("Finished."))
	s := NewServer(enabledCfg(stub.srv.URL), nil, nil)
	s.cfg.Agent.AskView = view
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	w := &cancelOnDoneWriter{ResponseRecorder: httptest.NewRecorder(), cancel: cancel}
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/agent/ask", strings.NewReader(`{"question":"Find lamps."}`))
	s.streamHandler().ServeHTTP(w, req)
	records := logRecords(t, logs.String(), "agent ask")
	if len(records) != 1 {
		t.Fatalf("ask lines = %d, want 1", len(records))
	}
	wantLogFields(t, records[0], map[string]any{"outcome": "canceled"})
}

func TestStreamHandlerClientCanceled(t *testing.T) {
	forAskViews(t, testStreamHandlerClientCanceled)
}

func testStreamHandlerClientCanceled(t *testing.T, view bool) {
	logs := make(streamAskLogSink, 2)
	previous := slog.Default()
	slog.SetDefault(obs.LogTo(logs))
	t.Cleanup(func() { slog.SetDefault(previous) })
	release := make(chan struct{})
	slow := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(slow.Close)
	t.Cleanup(func() { close(release) })
	cfg := enabledCfg(slow.URL)
	cfg.Agent.TimeoutS = 30
	cfg.Agent.Stream = true
	s := NewServer(cfg, nil, nil)
	s.cfg.Agent.AskView = view
	s.llm.backoff = nil

	front := httptest.NewServer(s.streamHandler())
	t.Cleanup(front.Close)

	ctx, cancel := context.WithCancel(context.Background())
	body, _ := json.Marshal(map[string]string{"question": "cancel me"})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, front.URL, strings.NewReader(string(body)))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := front.Client().Do(req)
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	defer resp.Body.Close()
	cancel()

	// The server-side handler must exit after the request context dies:
	// httptest.Server.Close blocks until outstanding handlers return, so a
	// bounded close proves the select loop (and the ask goroutine) stopped.
	closed := make(chan struct{})
	go func() {
		front.Close()
		close(closed)
	}()
	select {
	case <-closed:
	case <-time.After(2 * time.Second):
		t.Fatal("the stream handler did not exit after the client canceled")
	}
	select {
	case data := <-logs:
		records := logRecords(t, string(data), "agent ask")
		if len(records) != 1 || resp.Header.Get(askIDHeaderTest) == "" {
			t.Fatalf("cancel log = %s, response headers = %v", data, resp.Header)
		}
		wantLogFields(t, records[0], map[string]any{
			"ask_id": resp.Header.Get(askIDHeaderTest), "route": "ask", "outcome": "canceled",
			"question": "cancel me",
		})
	case <-time.After(2 * time.Second):
		t.Fatal("the canceled stream never produced an ask log")
	}
}

func TestStreamHandlerHeartbeat(t *testing.T) {
	forAskViews(t, testStreamHandlerHeartbeat)
}

func testStreamHandlerHeartbeat(t *testing.T, view bool) {
	old := streamPing
	streamPing = 40 * time.Millisecond
	t.Cleanup(func() { streamPing = old })

	release := make(chan struct{})
	slow := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(slow.Close)
	t.Cleanup(func() { close(release) })
	cfg := enabledCfg(slow.URL)
	cfg.Agent.TimeoutS = 30
	cfg.Agent.Stream = true
	s := NewServer(cfg, nil, nil)
	s.cfg.Agent.AskView = view
	s.llm.backoff = nil

	front := httptest.NewServer(s.streamHandler())
	t.Cleanup(front.Close)

	body, _ := json.Marshal(map[string]string{"question": "slow one"})
	resp, err := front.Client().Post(front.URL, "application/json", strings.NewReader(string(body)))
	if err != nil {
		t.Fatalf("Post: %v", err)
	}
	defer resp.Body.Close()

	reader := bufio.NewReader(resp.Body)
	found := false
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		line, err := reader.ReadString('\n')
		if err != nil {
			break
		}
		if strings.HasPrefix(line, ": ping") {
			found = true
			break
		}
	}
	if !found {
		t.Error("no heartbeat comment within 3s")
	}
}

func TestStatusStreamField(t *testing.T) {
	status := func(h http.Handler) (enabled, stream bool) {
		rr := doReq(t, h, http.MethodGet, "/v1/agent/status", "", nil)
		var body struct {
			Enabled bool `json:"enabled"`
			Stream  bool `json:"stream"`
		}
		if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
			t.Fatalf("status body %q: %v", rr.Body.String(), err)
		}
		return body.Enabled, body.Stream
	}

	disabled := NewServer(config.Config{}, nil, nil)
	if enabled, stream := status(disabled.StatusHandler()); enabled || stream {
		t.Errorf("disabled: enabled=%v stream=%v, want false/false", enabled, stream)
	}

	onCfg := enabledCfg("http://127.0.0.1:1")
	onCfg.Agent.Stream = true
	on := NewServer(onCfg, nil, nil)
	if enabled, stream := status(on.StatusHandler()); !enabled || !stream {
		t.Errorf("enabled+stream on: enabled=%v stream=%v, want true/true", enabled, stream)
	}
	on.llm.memoContentOnly()
	if enabled, stream := status(on.StatusHandler()); !enabled || !stream {
		t.Errorf("after content-only memo: enabled=%v stream=%v, want true/true (deltas still stream)", enabled, stream)
	}
	on.llm.memoStreamUnsupported()
	if enabled, stream := status(on.StatusHandler()); !enabled || stream {
		t.Errorf("after unsupported memo: enabled=%v stream=%v, want true/false", enabled, stream)
	}

	offCfg := enabledCfg("http://127.0.0.1:1")
	off := NewServer(offCfg, nil, nil) // Stream stays false
	if enabled, stream := status(off.StatusHandler()); !enabled || stream {
		t.Errorf("stream flag off: enabled=%v stream=%v, want true/false", enabled, stream)
	}
}

// TestStreamBearerPolicy pins that the mounted handler inherits the REST
// bearer policy (the 501 with a valid token proves the route is reached).
func TestStreamBearerPolicy(t *testing.T) {
	apiCfg := config.Config{}
	apiCfg.Server.APIKey = "sekret"
	rest := api.NewServer(apiCfg, nil, nil)
	agentSrv := NewServer(config.Config{}, nil, nil)
	rest.Mount("POST /v1/agent/ask", agentSrv.AskHandler())
	h := rest.Handler()

	rr := postStream(t, h, "hi")
	if rr.Code != http.StatusUnauthorized {
		t.Errorf("without token: code = %d, want 401", rr.Code)
	}
	rr = doReq(t, h, http.MethodPost, "/v1/agent/ask", `{"question":"hi"}`, map[string]string{
		"Authorization": "Bearer sekret", "Accept": askSSE,
	})
	if rr.Code != http.StatusNotImplemented {
		t.Errorf("with token (disabled agent): code = %d, want the handler's 501", rr.Code)
	}
}

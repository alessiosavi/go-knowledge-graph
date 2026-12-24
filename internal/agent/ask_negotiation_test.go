package agent

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/alessiosavi/go-knowledge-graph/internal/config"
)

func TestAskNegotiatedRepresentations(t *testing.T) {
	forAskViews(t, testAskNegotiatedRepresentations)
}

func testAskNegotiatedRepresentations(t *testing.T, view bool) {
	const jsonType = "application/json"
	const streamType = "text/event-stream"
	for _, tc := range []struct {
		name   string
		accept []string
		want   string
	}{
		{"default", nil, jsonType},
		{"wildcard", []string{"*/*"}, jsonType},
		{"JSON", []string{jsonType}, jsonType},
		{"SSE", []string{streamType}, streamType},
		{"SSE preferred", []string{"application/json;q=0.4", "text/event-stream;q=0.8"}, streamType},
		{"JSON preferred", []string{"text/event-stream;q=0.3, application/json;q=0.9"}, jsonType},
		{"JSON wins ties", []string{"text/event-stream, application/json"}, jsonType},
		{"specific JSON exclusion", []string{"application/json;q=0, */*;q=0.7"}, streamType},
		{"specific SSE exclusion", []string{"text/event-stream;q=0, text/*;q=1, application/json;q=0.2"}, jsonType},
		{"both excluded", []string{"text/event-stream;q=0, application/json;q=0, */*"}, ""},
		{"unsupported", []string{"image/png"}, ""},
		{"invalid weight", []string{"text/event-stream;q=NaN"}, ""},
		{"exponent weight", []string{"text/event-stream;q=1e0", "application/json;q=0.5"}, jsonType},
		{"signed weight", []string{"text/event-stream;q=+1", "application/json;q=0.5"}, jsonType},
		{"quoted weight", []string{`text/event-stream;q="1"`, "application/json;q=0.5"}, jsonType},
		{"four fractional digits", []string{"text/event-stream;q=0.9999", "application/json;q=0.5"}, jsonType},
		{"extended weight parameter", []string{"text/event-stream;q*=UTF-8''1", "application/json;q=0.5"}, jsonType},
		{"positive fraction above one", []string{"text/event-stream;q=1.001", "application/json;q=0.5"}, jsonType},
		{"leading zero", []string{"text/event-stream;q=01", "application/json;q=0.5"}, jsonType},
		{"empty fraction", []string{"text/event-stream;q=1., application/json;q=0."}, streamType},
		{"three fractional digits", []string{"text/event-stream; Q=0.501, application/json;q=0.500"}, streamType},
		{"one with three zeroes", []string{"text/event-stream;q=1.000, application/json;q=0.999"}, streamType},
		{"empty media parameter", []string{"text/event-stream; , application/json;q=0.5"}, streamType},
		{"trailing empty media parameter", []string{"text/event-stream;q=0.6;, application/json;q=0.5"}, streamType},
		{"empty parameters preserve SSE exclusion", []string{"text/event-stream; ; q=0, text/*;q=1, application/json;q=0.5"}, jsonType},
		{"empty parameters with whitespace and mixed case", []string{"TEXT/EVENT-STREAM \t;\t; Q=0.8; \t; , Application/JSON;q=0.5"}, streamType},
		{"duplicate weight", []string{"text/event-stream;q=0.8;;Q=0.7, application/json;q=0.5"}, jsonType},
		{"unsupported media parameter", []string{`text/event-stream;q=0.8;;profile="a,b", application/json;q=0.5`}, jsonType},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stub := newLLMStub(t, contentReply("plain answer"))
			s := NewServer(enabledCfg(stub.srv.URL), nil, nil)
			s.cfg.Agent.AskView = view
			req := httptest.NewRequest(http.MethodPost, "/v1/agent/ask", strings.NewReader(`{"question":"Q"}`))
			req.Header["Accept"] = tc.accept
			rr := httptest.NewRecorder()
			s.AskHandler().ServeHTTP(rr, req)
			if rr.Header().Get("Vary") != "Accept" || rr.Header().Get("Cache-Control") != "no-store, no-transform" {
				t.Errorf("negotiation headers: %v", rr.Header())
			}
			if tc.want == "" {
				if rr.Code != http.StatusNotAcceptable {
					t.Errorf("status = %d, want 406, body %s", rr.Code, rr.Body)
				}
				return
			}
			if rr.Code != http.StatusOK || rr.Header().Get("Content-Type") != tc.want {
				t.Fatalf("status = %d, Content-Type = %q, want 200 %s, body %s", rr.Code, rr.Header().Get("Content-Type"), tc.want, rr.Body)
			}
			if tc.want == streamType {
				if rr.Header().Get("X-Accel-Buffering") != "no" || !rr.Flushed {
					t.Errorf("stream was not flushed without buffering: %v", rr.Header())
				}
				events := parseSSE(t, rr.Body.String())
				var names []string
				for _, ev := range events {
					names = append(names, ev.name)
				}
				if !slices.Equal(names, []string{"comment", "status", "delta", "done"}) || !strings.Contains(events[len(events)-1].data, `"answer":"plain answer"`) {
					t.Fatalf("SSE events = %#v", events)
				}
			}
		})
	}
}

func TestNegotiatedAskErrorsBeforeAndAfterSSE(t *testing.T) {
	forAskViews(t, testNegotiatedAskErrorsBeforeAndAfterSSE)
}

func testNegotiatedAskErrorsBeforeAndAfterSSE(t *testing.T, view bool) {
	stub := newLLMStub(t, stubResponse{status: http.StatusForbidden, body: `{"error":{"message":"denied"}}`})
	s := NewServer(enabledCfg(stub.srv.URL), nil, nil)
	s.cfg.Agent.AskView = view
	h := s.AskHandler()
	header := map[string]string{"Accept": "text/event-stream"}
	rr := doReq(t, h, http.MethodPost, "/v1/agent/ask", `{}`, header)
	if rr.Code != http.StatusBadRequest || rr.Flushed || rr.Header().Get("Content-Type") != "application/json" {
		t.Errorf("preflight error = %d, flushed = %t, %v", rr.Code, rr.Flushed, rr.Header())
	}
	rr = doReq(t, h, http.MethodPost, "/v1/agent/ask", `{"question":"Q"}`, header)
	events := parseSSE(t, rr.Body.String())
	if rr.Code != http.StatusOK || len(events) != 3 || events[0].name != "comment" || events[2].name != "error" {
		t.Errorf("after preflight: status = %d, events = %v", rr.Code, events)
	}
}

func TestNegotiatedAskSSEWire(t *testing.T) {
	forAskViews(t, testNegotiatedAskSSEWire)
}

func testNegotiatedAskSSEWire(t *testing.T, view bool) {
	s, _ := newAskWireServer(t, true)
	s.cfg.Agent.AskView = view
	req := httptest.NewRequest(http.MethodPost, "/v1/agent/ask", strings.NewReader(askWireQuestion))
	req.Header.Set("Accept", "text/event-stream")
	rr := &askStreamRecorder{ResponseRecorder: httptest.NewRecorder()}
	s.AskHandler().ServeHTTP(rr, req)
	const opening = ": connected\n\n"
	rest, found := strings.CutPrefix(rr.Body.String(), opening)
	if rr.Code != http.StatusOK || !found || len(rr.flushOffsets) == 0 || rr.flushOffsets[0] != len(opening) {
		t.Fatalf("opening SSE comment was not flushed separately (status %d, flushes %v)", rr.Code, rr.flushOffsets)
	}
	checkAskWireGolden(t, "ask-stream.golden.txt", []byte(rest))
}

func TestDeprecatedStreamSuccessorHeader(t *testing.T) {
	forAskViews(t, testDeprecatedStreamSuccessorHeader)
}

func testDeprecatedStreamSuccessorHeader(t *testing.T, view bool) {
	s := NewServer(config.Config{}, nil, nil)
	s.cfg.Agent.AskView = view
	rr := postStream(t, s.StreamHandler(), "Q")
	if rr.Code != http.StatusNotImplemented || rr.Header().Get("Deprecation") != "true" || rr.Header().Get("Link") != `</v1/agent/ask>; rel="successor-version"` {
		t.Errorf("legacy stream response = %d, %v", rr.Code, rr.Header())
	}
}

func TestAgentStatusEmptyDeprecatedRoutes(t *testing.T) {
	s := NewServer(config.Config{}, nil, nil)
	rr := doReq(t, s.StatusHandler(), http.MethodGet, "/v1/agent/status", "", nil)
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), `"deprecated_routes":{}`) {
		t.Errorf("status = %d, body = %s", rr.Code, rr.Body)
	}
}

package agent

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/alessiosavi/go-knowledge-graph/internal/config"
	"github.com/alessiosavi/go-knowledge-graph/internal/graph"
)

func TestAskContextValidation(t *testing.T) {
	turn := HistoryTurn{Role: "user", Text: strings.Repeat("x", 1000)}
	sixTurns := append(slices.Repeat([]HistoryTurn{turn}, 4),
		HistoryTurn{Role: "assistant", Text: strings.Repeat("é", 48)},
		HistoryTurn{Role: "user", Text: ""})
	contextJSON := func(ids []string, history []HistoryTurn) string {
		data, err := json.Marshal(AnswerContext{ProductIDs: ids, History: history})
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	for _, tc := range []struct {
		name, input, kind, detail string
		noDomain, settingOff      bool
	}{
		{name: "all limits", input: contextJSON(slices.Repeat([]string{lampA}, 10), sixTurns)},
		{name: "null", input: "null"},
		{name: "null setting off", input: "null", settingOff: true},
		{name: "history without domain", input: `{"history":[{"role":"user","text":"Earlier unscoped request"}]}`, noDomain: true},
		{name: "too many turns", input: contextJSON(nil, append(slices.Clone(sixTurns), HistoryTurn{Role: "user"})),
			kind: "invalid_context", detail: "context history accepts at most 6 turns"},
		{name: "turn too long", input: contextJSON(nil, []HistoryTurn{{Role: "user", Text: turn.Text + "x"}}),
			kind: "invalid_context", detail: "context history text must be at most 1000 characters per turn"},
		{name: "total too long", input: contextJSON(nil, append(slices.Clone(sixTurns[:5]), HistoryTurn{Role: "user", Text: "x"})),
			kind: "invalid_context", detail: "context history text must be at most 4 KiB in total"},
		{name: "too many ids", input: contextJSON(slices.Repeat([]string{lampA}, 11), nil),
			kind: "invalid_context", detail: "context accepts at most 10 product IDs"},
		{name: "ids without domain", input: contextJSON([]string{lampA}, nil), noDomain: true,
			kind: "invalid_context", detail: "require a domain"},
		{name: "foreign id", input: contextJSON([]string{"other.example:1"}, nil),
			kind: "invalid_context", detail: "context product IDs must have a valid store prefix bound to the domain and be at most 1 KiB"},
		{name: "bad role", input: `{"history":[{"role":"system","text":"Earlier text"}]}`,
			kind: "invalid_context", detail: "context history roles must be user or assistant"},
		{name: "missing text", input: `{"history":[{"role":"user"}]}`,
			kind: "invalid_context", detail: "context history text is required"},
		{name: "unknown context field", input: `{"extra":true}`, kind: "invalid_request", detail: `unknown object member name "extra" within "/context"`},
		{name: "unknown turn field", input: `{"history":[{"extra":true}]}`, kind: "invalid_request", detail: `unknown object member name "extra" within "/context/history/0"`},
		{name: "wrong context type", input: "[]", kind: "invalid_request", detail: "/context"},
		{name: "wrong history type", input: `{"history":{}}`, kind: "invalid_request", detail: "/context/history"},
		{name: "wrong text type", input: `{"history":[{"role":"user","text":3}]}`, kind: "invalid_request", detail: "/context/history/0/text"},
		{name: "null history", input: `{"history":null}`, kind: "invalid_request", detail: "/context/history"},
		{name: "null turn", input: `{"history":[null]}`, kind: "invalid_request", detail: "/context/history/0"},
		{name: "null role", input: `{"history":[{"role":null,"text":""}]}`, kind: "invalid_request", detail: "/context/history/0/role"},
		{name: "null text", input: `{"history":[{"role":"user","text":null}]}`, kind: "invalid_request", detail: "/context/history/0/text"},
		{name: "null products", input: `{"product_ids":null}`, kind: "invalid_request", detail: "/context/product_ids"},
		{name: "null product", input: `{"product_ids":[null]}`, kind: "invalid_request", detail: "/context/product_ids/0"},
		{name: "setting off", input: "{}", settingOff: true,
			kind: "invalid_request", detail: "context is not supported on this server"},
	} {
		for _, route := range instructionAskRoutes {
			t.Run(tc.name+"/"+route.name, func(t *testing.T) {
				s, stub, _ := newAskViewFixture(t, 2, contentReply("A lamp."))
				s.cfg.Agent.AskView = !tc.settingOff
				domain := answerTestDomain
				if tc.noDomain {
					domain = ""
				}
				// Unknown fields outside context retain the lenient ask decoder.
				body := fmt.Sprintf(`{"question":"Find lamps","domain":%q,"extra":true,"context":%s}`, domain, tc.input)
				rr := route.post(t, s, body)
				stub.srv.Close()
				if tc.kind == "" {
					expectAnswerHTTP(t, rr, http.StatusOK, "", "")
					if !strings.Contains(rr.Body.String(), "A lamp.") || len(stub.requests) != 1 {
						t.Fatalf("ask did not complete: %s", rr.Body)
					}
					if tc.noDomain && !bytes.Contains(stub.requestBodies[0], []byte("Earlier unscoped request")) {
						t.Fatal("provider did not receive unscoped history")
					}
					return
				}
				expectAnswerHTTP(t, rr, http.StatusBadRequest, tc.kind, "")
				if rr.Flushed || rr.Header().Get("Content-Type") != "application/json" || len(stub.requests) != 0 {
					t.Fatalf("rejected request was not a provider-free JSON preflight response: %s", rr.Body)
				}
				var got errorBody
				if err := json.Unmarshal(rr.Body.Bytes(), &got); err != nil || !strings.Contains(got.Detail, tc.detail) {
					t.Fatalf("detail = %q, want %q (%v)", got.Detail, tc.detail, err)
				}
			})
		}
	}
}

func TestAskContextDomainStores(t *testing.T) {
	for _, tc := range []struct {
		name, input string
		readErr     error
		status      int
		kind        string
	}{
		{"reuse binding", `{"product_ids":["` + lampA + `"]}`, nil, 200, ""},
		{"graph failure", `{"product_ids":["` + lampA + `"]}`, errors.New("graph unavailable"), 502, "agent_error"},
		{"graph timeout", `{"product_ids":["` + lampA + `"]}`, graph.ErrQueryTimeout, 504, "agent_timeout"},
		{"history only tolerates graph failure", `{"history":[{"role":"user","text":"Earlier text"}]}`, errors.New("graph unavailable"), 200, ""},
	} {
		for _, route := range instructionAskRoutes {
			t.Run(tc.name+"/"+route.name, func(t *testing.T) {
				s, stub, store := newAskViewFixture(t, 2, contentReply("A lamp."))
				s.cfg.Agent.AskView = true
				reads := 0
				store.domains = func(context.Context, string) (bool, []string, error) {
					reads++
					return true, []string{"shop.example"}, tc.readErr
				}
				body := fmt.Sprintf(`{"question":"Find lamps","domain":%q,"context":%s}`, answerTestDomain, tc.input)
				rr := route.post(t, s, body)
				stub.srv.Close()
				expectAnswerHTTP(t, rr, tc.status, tc.kind, "")
				if reads != 1 {
					t.Errorf("domain store reads = %d, want 1", reads)
				}
				if strings.Contains(rr.Body.String(), "graph unavailable") {
					t.Errorf("reply shows the internal error: %s", rr.Body)
				}
				if tc.kind != "" && (rr.Flushed || len(stub.requests) != 0) {
					t.Errorf("graph failure reached the stream or provider: %s", rr.Body)
				}
				if tc.kind == "" && !strings.Contains(rr.Body.String(), "A lamp.") {
					t.Errorf("ask did not complete: %s", rr.Body)
				}
			})
		}
	}
}

func TestAskContextFullLog(t *testing.T) {
	logs := captureAskLogs(t)
	s, _, _ := newAskViewFixture(t, 2, contentReply("A lamp."))
	s.cfg.Agent.AskView = true
	s.cfg.Agent.Log = config.AgentLogFull
	const history = `[{"role":"user","text":"Earlier private fixture text"}]`
	body := fmt.Sprintf(`{"question":"Find lamps","domain":%q,"context":{"product_ids":[%q],"history":%s}}`, answerTestDomain, lampA, history)
	rr := postAsk(t, s.AskHandler(), body)
	expectAnswerHTTP(t, rr, http.StatusOK, "", "")
	if strings.Contains(logs.String(), "Earlier private fixture text") {
		t.Fatal("full log contains history text")
	}
	records := logRecords(t, logs.String(), "agent ask")
	if len(records) != 1 {
		t.Fatalf("got %d ask logs, want one", len(records))
	}
	wantLogFields(t, records[0], map[string]any{
		"supplied_history_turns": float64(1),
		"history_sha256":         fmt.Sprintf("%x", sha256.Sum256([]byte(history))),
	})
	if got, ok := records[0]["context_product_ids"].([]any); !ok || !slices.Equal(got, []any{lampA}) {
		t.Errorf("context_product_ids = %v, want [%s]", got, lampA)
	}
}

func TestAgentStatusAskContext(t *testing.T) {
	for _, tc := range []struct {
		enabled, view bool
	}{{true, true}, {true, false}, {false, true}, {false, false}} {
		t.Run(fmt.Sprintf("enabled=%t/view=%t", tc.enabled, tc.view), func(t *testing.T) {
			s, _, _ := newAskViewFixture(t, 2)
			s.cfg.Agent.Enabled, s.cfg.Agent.AskView = tc.enabled, tc.view
			rr := doReq(t, s.StatusHandler(), http.MethodGet, "/v1/agent/status", "", nil)
			body := termWireBody(t, rr.Body.Bytes())
			got, present := body["ask_context"]
			want := tc.enabled && tc.view
			if rr.Code != http.StatusOK || present != want || (present && got != true) {
				t.Fatalf("status %d: ask_context=%v (present=%t), want present=%t and value true when present", rr.Code, got, present, want)
			}
		})
	}
}

func TestAskFailureLogOff(t *testing.T) {
	const echoed = "Earlier private fixture text"
	for _, view := range []bool{false, true} {
		for _, route := range instructionAskRoutes {
			t.Run(fmt.Sprintf("view=%t/%s", view, route.name), func(t *testing.T) {
				logs := captureAskLogs(t)
				s, _, _ := newAskViewFixture(t, 2, stubResponse{status: 413, body: `{"error":{"message":"too long: ` + echoed + `"}}`})
				s.cfg.Agent.AskView, s.cfg.Agent.Log = view, config.AgentLogOff
				route.post(t, s, fmt.Sprintf(`{"question":"Find lamps","domain":%q}`, answerTestDomain))
				if strings.Contains(logs.String(), echoed) {
					t.Errorf("log level off shows the provider's error text: %s", logs)
				}
				message := "agent: ask failed"
				if route.name != "json" {
					message = "agent: ask stream failed"
				}
				records := logRecords(t, logs.String(), message)
				if len(records) != 1 {
					t.Fatalf("failure warnings = %d, want 1", len(records))
				}
				if got := records[0]; got["error_class"] != "agent_error" || got["upstream_status"] != float64(413) || got["ask_id"] == "" {
					t.Errorf("failure warning = %v", got)
				}
			})
		}
	}
}

func TestAskHTTPObservesPreflightFailures(t *testing.T) {
	for _, accept := range []string{"application/json", "text/event-stream", "image/png"} {
		for _, test := range []struct {
			name, body string
			graphErr   error
			want       int
		}{
			{"invalid context", `{"question":"Fixture","context":{"product_ids":["fixture.invalid:item"]}}`, nil, 400},
			{"failed graph read", fmt.Sprintf(`{"question":"Fixture","domain":%q,"context":{"product_ids":[%q]}}`, answerTestDomain, lampA), errors.New("fixture graph unavailable"), 502},
		} {
			t.Run(accept+"/"+test.name, func(t *testing.T) {
				s, stub, store := newAskViewFixture(t, 2)
				s.cfg.Agent.AskView = true
				store.domains = func(context.Context, string) (bool, []string, error) { return false, nil, test.graphErr }
				var observation EvalObservation
				req := httptest.NewRequest(http.MethodPost, "/v1/agent/ask", strings.NewReader(test.body))
				req.Header.Set("Accept", accept)
				req.Header.Set("Content-Type", "application/json")
				rr := httptest.NewRecorder()
				s.AskHandler().ServeHTTP(rr, req.WithContext(WithEvalObservation(t.Context(), &observation)))
				want := test.want
				if accept == "image/png" {
					want = 406
				}
				stub.srv.Close()
				if rr.Code != want || observation.Err == nil || len(stub.requests) != 0 {
					t.Fatalf("HTTP %d, observer error %v, model calls %d; want HTTP %d and an observed preflight failure", rr.Code, observation.Err, len(stub.requests), want)
				}
			})
		}
	}
}

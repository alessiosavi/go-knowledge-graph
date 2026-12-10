package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/alessiosavi/go-knowledge-graph/internal/config"
	"github.com/alessiosavi/go-knowledge-graph/internal/obs"
)

func TestResponsesCallerAttestation(t *testing.T) {
	const key = "synthetic-edge-assertion"
	for _, tc := range []struct {
		name, configKey, caller, want, wantSource string
		assertions                                []string
	}{
		{"trusted", key, "alice", "alice", "edge_attested", []string{key}},
		{"edge login named direct", key, "direct", "direct", "edge_attested", []string{key}},
		{"untrusted", key, "mallory", "direct", "direct", []string{"wrong-edge-assertion"}},
		{"missing", key, "mallory", "direct", "direct", nil},
		{"duplicate", key, "mallory", "direct", "direct", []string{key, key}},
		{"empty caller", key, "", "direct", "direct", []string{key}},
		{"unconfigured", "", "mallory", "direct", "direct", []string{""}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := config.Config{}
			cfg.Server.EdgeAssertionKey = tc.configKey
			s := NewServer(cfg, nil, nil)
			var access bytes.Buffer
			h := s.withResponseCaller(obs.RequestLogger(obs.LogTo(&access))(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if caller := obs.ResponseCaller(r.Context()); caller.Name != tc.want || string(caller.Source) != tc.wantSource {
					t.Errorf("context caller = %+v, want %q with source %q", caller, tc.want, tc.wantSource)
				}
				if ask := obs.AgentAsk(r.Context()); ask == nil || ask.ID != w.Header().Get(obs.AgentAskIDHeader) {
					t.Error("ask ID in context does not match the response header")
				}
				w.WriteHeader(http.StatusNoContent)
			})))
			r := httptest.NewRequest(http.MethodPost, ResponsesPath, nil)
			r.Header.Set("X-Gkg-Caller", tc.caller)
			for _, value := range tc.assertions {
				r.Header.Add("X-Gkg-Edge-Assertion", value)
			}
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			var record struct {
				Caller       string `json:"caller"`
				CallerSource string `json:"caller_source"`
				AskID        string `json:"ask_id"`
			}
			if err := json.Unmarshal(access.Bytes(), &record); err != nil || record.Caller != tc.want ||
				record.CallerSource != tc.wantSource ||
				record.AskID == "" || record.AskID != w.Result().Header.Get(obs.AgentAskIDHeader) || strings.Contains(access.String(), key) {
				t.Fatalf("unexpected access record %s (%v)", access.Bytes(), err)
			}
		})
	}
}

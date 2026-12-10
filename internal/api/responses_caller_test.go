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
		name, configKey, caller, want string
		assertions                    []string
	}{
		{"trusted", key, "alice", "alice", []string{key}},
		{"untrusted", key, "mallory", "direct", []string{"wrong-edge-assertion"}},
		{"missing", key, "mallory", "direct", nil},
		{"duplicate", key, "mallory", "direct", []string{key, key}},
		{"empty caller", key, "", "direct", []string{key}},
		{"unconfigured", "", "mallory", "direct", []string{""}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := config.Config{}
			cfg.Server.EdgeAssertionKey = tc.configKey
			s := NewServer(cfg, nil, nil)
			var access bytes.Buffer
			h := s.withResponseCaller(obs.RequestLogger(obs.LogTo(&access))(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				identity, ok := obs.ResponseRequestFrom(r.Context())
				if !ok || identity.Caller != tc.want || identity.ID != w.Header().Get(obs.AskIDHeader) {
					t.Errorf("unexpected context identity %+v", identity)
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
				Caller string `json:"caller"`
				AskID  string `json:"ask_id"`
			}
			if err := json.Unmarshal(access.Bytes(), &record); err != nil || record.Caller != tc.want ||
				record.AskID != w.Header().Get(obs.AskIDHeader) || strings.Contains(access.String(), key) {
				t.Fatalf("unexpected access record %s (%v)", access.Bytes(), err)
			}
		})
	}
}

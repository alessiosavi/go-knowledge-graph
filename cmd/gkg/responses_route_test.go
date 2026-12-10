package main

import (
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/alessiosavi/go-knowledge-graph/internal/config"
)

func TestResponsesRouteBearerAndEnablePolicy(t *testing.T) {
	cfg := config.Config{}
	cfg.Server.APIKey = "fixture-key"
	h := newAPIServer(cfg, nil, nil, nil, nil).Handler()
	for _, tc := range []struct {
		name, auth, code string
		status           int
	}{
		{"missing bearer", "", "unauthorized", http.StatusUnauthorized},
		{"disabled", "Bearer fixture-key", "agent_disabled", http.StatusNotImplemented},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodPost, "/v1/agent/responses", strings.NewReader(`{"input":"Lamps?","domain":"catalog"}`))
			r.Header.Set("Authorization", tc.auth)
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if w.Code != tc.status || !strings.Contains(w.Body.String(), `"error":"`+tc.code+`"`) {
				t.Fatalf("got %d %s, want %d %s", w.Code, w.Body, tc.status, tc.code)
			}
			if id := w.Header().Get("X-Gkg-Ask-Id"); !regexp.MustCompile(`^ask_[0-9a-f]{24}$`).MatchString(id) {
				t.Errorf("unexpected ask id %q", id)
			}
		})
	}
}

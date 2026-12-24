package agent

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"strings"
	"testing"

	"github.com/alessiosavi/go-knowledge-graph/internal/config"
	"github.com/alessiosavi/go-knowledge-graph/internal/graph"
	"github.com/alessiosavi/go-knowledge-graph/internal/llmauth"
)

func TestEvalResponsePromptsDeterministicCallerVariants(t *testing.T) {
	var cfg config.Config
	cfg.Agent.AnswerNamedProducts = true
	got := EvalResponsePrompts(cfg)
	if !maps.Equal(got, EvalResponsePrompts(cfg)) || len(got) != 3 {
		t.Fatal("eval must bind stable default, append and replace prompt variants")
	}
	for _, mode := range []string{"default", "append", "replace"} {
		prompt := got[mode]
		for _, system := range []string{prompt.System, prompt.FinalSystem} {
			assertResponseDateRules(t, system, "0001-01-01")
			if strings.Contains(system, `<caller_instructions nonce="`) != (mode != "default") ||
				strings.Contains(system, "GitHub-flavoured Markdown") != (mode != "replace") ||
				strings.Contains(system, answerLanguageRule) != (mode != "replace") {
				t.Errorf("unexpected eval caller layer for %s", mode)
			}
		}
		if !strings.Contains(prompt.User, answerNamedProductsHeading) || !strings.Contains(prompt.FinalUser, answerNamedProductsHeading) {
			t.Errorf("missing eval catalogue fixture for %s", mode)
		}
	}
}

func TestEvalServerMissingGraph(t *testing.T) {
	cfg := enabledCfg("http://unused.invalid")
	cfg.Agent.AnswerEnabled = true
	var store *graph.Store
	s := NewEvalServer(cfg, store, nil, WithEvalTransport(roundTripFunc(func(*http.Request) (*http.Response, error) {
		t.Fatal("an answer without a graph reached the provider")
		return nil, nil
	}), nil))
	expectAnswerHTTP(t, postResponse(s, validResponseInput), http.StatusBadGateway, "hydration_error", "")
	expectAnswerHTTP(t, postResponse(s, fullResponseInput), http.StatusBadGateway, "hydration_error", "")
}

func TestEvalAgentErrorClasses(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		err        error
		permanent  bool
	}{
		{name: "success"},
		{name: "permanent auth", want: "auth", err: &llmauth.AuthPermanent{}, permanent: true},
		{name: "transient auth", want: "auth", err: &llmauth.AuthTransient{}},
		{name: "deadline", want: "timeout", err: fmt.Errorf("wrapped: %w", context.DeadlineExceeded)},
		{name: "static 401", want: "auth", err: &providerError{status: 401}, permanent: true},
		{name: "static 403", want: "auth", err: &providerError{status: 403}, permanent: true},
		{name: "429", want: "rate_limited", err: &providerError{status: 429}},
		{name: "5xx", want: "provider_5xx", err: &providerError{status: 503}},
		{name: "4xx", want: "provider_4xx", err: &providerError{status: 404}},
		{name: "settings rejected", want: "provider_4xx", err: &generationRejection{&providerError{status: 422}}},
		{name: "status zero", want: "unreachable", err: &providerError{}},
		{name: "other", want: "other", err: errors.New("decode error")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got, permanent := EvalErrorClass(tc.err); got != tc.want || permanent != tc.permanent {
				t.Fatalf("class=%q permanent=%t, want %q %t", got, permanent, tc.want, tc.permanent)
			}
		})
	}
}

package agent

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/alessiosavi/go-knowledge-graph/internal/conversation"
)

func TestAnswerFailureClassification(t *testing.T) {
	const timeoutDetail = "the agent timed out before answering"
	const hydrationDetail = "could not read graph data for the answer"
	const storageDetail = "conversation storage operation failed"
	ctx := t.Context()
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	provider := &providerError{status: http.StatusUnauthorized}
	wrappedTimeout := fmt.Errorf("provider: %w", context.DeadlineExceeded)
	graphRead := fmt.Errorf("%w: %w", errAnswerGraphRead, provider)
	replayRead := fmt.Errorf("%w: %w", errResponseReplayRead, conversation.ErrNotFound)
	compaction := errors.Join(errCompactionFailed, replayRead, graphRead)
	s := &Server{}

	for _, tc := range []struct {
		name         string
		classify     func(context.Context, error) *answerFailure
		ctx          context.Context
		err, cause   error
		match        error
		status       int
		kind, detail string
	}{
		{"timeout before timer fires", classifyAnswerTimeout, elapsedAnswerContext{ctx}, provider, context.DeadlineExceeded, context.DeadlineExceeded, 504, "agent_timeout", timeoutDetail},
		{"wrapped timeout", classifyAnswerTimeout, ctx, wrappedTimeout, wrappedTimeout, context.DeadlineExceeded, 504, "agent_timeout", timeoutDetail},
		{"canceled read", classifyAnswerReadFailure, canceled, graphRead, context.Canceled, context.Canceled, 504, "agent_timeout", timeoutDetail},
		{"graph read", classifyAnswerReadFailure, ctx, graphRead, graphRead, provider, 502, "hydration_error", hydrationDetail},
		{"provider", s.classifyAnswerRunFailure, ctx, provider, provider, provider, 502, "agent_error", "the agent provider rejected the request (HTTP 401)"},
		{"run timeout wins", s.classifyAnswerRunFailure, canceled, compaction, context.Canceled, context.Canceled, 504, "agent_timeout", timeoutDetail},
		{"compaction wins", s.classifyAnswerRunFailure, ctx, compaction, compaction, errCompactionFailed, 502, "compaction_failed", "conversation could not be compacted within the model input budget"},
		{"replay not found", s.classifyAnswerRunFailure, ctx, replayRead, replayRead, conversation.ErrNotFound, 404, "response_not_found", "response not found"},
		{"graph read in run", s.classifyAnswerRunFailure, ctx, graphRead, graphRead, provider, 502, "hydration_error", hydrationDetail},
		{"conversation deleted", classifyConversationFailure, ctx, conversation.ErrConversationDeleted, conversation.ErrConversationDeleted, conversation.ErrConversationDeleted, 409, "conversation_deleted", "conversation was deleted"},
		{"storage error", classifyConversationFailure, ctx, provider, provider, provider, 502, "storage_error", storageDetail},
		{"storage timeout", classifyConversationFailure, canceled, conversation.ErrNotFound, context.Canceled, context.Canceled, 504, "agent_timeout", timeoutDetail},
	} {
		t.Run(tc.name, func(t *testing.T) {
			failure := tc.classify(tc.ctx, tc.err)
			if failure == nil {
				t.Fatal("expected a classified failure")
			}
			if failure.status != tc.status || failure.kind != tc.kind || failure.detail != tc.detail {
				t.Errorf("failure = %d %q %q, want %d %q %q",
					failure.status, failure.kind, failure.detail, tc.status, tc.kind, tc.detail)
			}
			if !errors.Is(failure, tc.match) {
				t.Errorf("failure %v does not wrap %v", failure, tc.match)
			}
			if tc.match == provider {
				var got *providerError
				if !errors.As(failure, &got) || got != provider {
					t.Errorf("provider cause = %v, want %v", got, provider)
				}
			}
			rr := httptest.NewRecorder()
			w := &askHTTPWriter{ResponseWriter: rr}
			if cause := writeAnswerFailure(w, failure); cause != tc.cause {
				t.Errorf("writer cause = %v, want original cause %v", cause, tc.cause)
			}
			expectAnswerHTTP(t, rr, tc.status, tc.kind, tc.detail)
			if w.failureClass != tc.kind {
				t.Errorf("logged failure class = %q, want %q", w.failureClass, tc.kind)
			}
		})
	}
}

func TestExecuteAnswerClassifiesRunFailureBeforeCancel(t *testing.T) {
	req := answerRequest{Question: "Find lamps", Domain: answerTestDomain}
	for _, tc := range []struct {
		name         string
		transport    roundTripFunc
		status       int
		kind, detail string
	}{
		{"deadline", func(r *http.Request) (*http.Response, error) {
			r.Body.Close()
			<-r.Context().Done()
			return nil, r.Context().Err()
		}, 504, "agent_timeout", "the agent timed out before answering"},
		{"provider rejected request", func(r *http.Request) (*http.Response, error) {
			r.Body.Close()
			return &http.Response{StatusCode: http.StatusUnauthorized, Body: http.NoBody}, nil
		}, 502, "agent_error", "the agent provider rejected the request (HTTP 401)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := NewServer(enabledCfg("http://provider.test"), nil, nil)
			s.store = &answerHTTPStore{}
			s.timeout = 200 * time.Millisecond
			called := false
			s.llm.http.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
				called = true
				return tc.transport(r)
			})
			_, failure := s.executeAnswer(t.Context(), req, nil, &responseRunState{}, time.Now())
			if !called || failure == nil {
				t.Fatalf("provider called = %t, failure = %v", called, failure)
			}
			if failure.status != tc.status || failure.kind != tc.kind || failure.detail != tc.detail {
				t.Fatalf("failure = %d %q %q, want %d %q %q",
					failure.status, failure.kind, failure.detail, tc.status, tc.kind, tc.detail)
			}
			if tc.status == 504 && !errors.Is(failure, context.DeadlineExceeded) {
				t.Errorf("deadline failure wraps %v", failure.cause)
			}
		})
	}
}

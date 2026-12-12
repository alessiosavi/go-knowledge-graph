package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"time"

	"github.com/alessiosavi/go-knowledge-graph/internal/conversation"
	"github.com/alessiosavi/go-knowledge-graph/internal/obs"
)

func (s *Server) answerEnabled() bool {
	return s.cfg.Agent.Enabled && s.cfg.Agent.AnswerEnabled
}

type answerHTTPResult struct {
	answer    answerData
	requested []string
	resolved  map[string]string
	scope     []string
	context   *AnswerContext
	seen      *seenIndex
}

func (s *Server) executeHTTPAnswer(w http.ResponseWriter, ctx context.Context, req answerRequest, input *responseHTTPContext, response *responseRunState, start time.Time) (answerHTTPResult, error) {
	ctx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	state := response.conversation
	ctx, stores, turnContext, err := s.prepareAnswer(w, ctx, req.Domain, input, state)
	if err != nil {
		return answerHTTPResult{}, err
	}
	req.Context = turnContext
	run, err := s.runStructuredAnswer(ctx, req, stores, response)
	if err := s.writeAnswerRunError(w, ctx, err); err != nil {
		return answerHTTPResult{}, err
	}
	result := answerHTTPResult{scope: requestScope(ctx).Domains, context: turnContext, seen: run.Seen}
	if turnContext != nil {
		result.requested = turnContext.ProductIDs
	}
	if state != nil && len(state.requested) != 0 {
		result.requested = slices.Concat(state.requested, result.requested)
	}
	marks := resolveResponseMarks(run.Text, run.Seen, run.maxProducts)
	result.answer, result.resolved, err = s.hydrateAnswer(w, ctx, req.Domain, run, marks, result.requested, state != nil && state.save, start)
	return result, err
}

func agentRequestLimit(raw json.RawMessage, field string, cap int) (int, error) {
	if raw == nil {
		return cap, nil
	}
	var limit int
	if err := json.Unmarshal(raw, &limit); err != nil || limit < 1 || limit > cap {
		return 0, fmt.Errorf("%s must be an integer between 1 and %d", field, cap)
	}
	return limit, nil
}

func (s *Server) prepareAnswer(w http.ResponseWriter, ctx context.Context, domain string, input *responseHTTPContext, state *responseConversation) (context.Context, []string, *AnswerContext, error) {
	if s.store == nil {
		return ctx, nil, nil, writeAnswerReadError(w, ctx, errors.New("graph store is unavailable"))
	}
	exists, stores, err := s.store.DomainStores(ctx, domain)
	if err := writeAnswerReadError(w, ctx, err); err != nil {
		return ctx, nil, nil, err
	}
	if !exists {
		if state != nil && state.parent != nil {
			return ctx, nil, nil, writeConversationError(w, ctx, conversation.ErrNotFound)
		}
		writeError(w, http.StatusBadRequest, "invalid_request", "unknown_domain")
		return ctx, nil, nil, errAskRejected
	}
	turnContext, err := input.validate(stores)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_context", err.Error())
		return ctx, nil, nil, err
	}
	scope, err := s.resolveRequestScope(ctx, domain)
	if err := writeAnswerReadError(w, ctx, err); err != nil {
		return ctx, nil, nil, err
	}
	if state != nil && state.parent != nil {
		if !responseScopeContains(scope, state.parent.AuthorizationScope) {
			return ctx, nil, nil, writeConversationError(w, ctx, conversation.ErrNotFound)
		}
		if state.requestedUser != "" && state.requestedUser != state.user {
			writeError(w, http.StatusBadRequest, "invalid_request", "user must match the conversation")
			return ctx, nil, nil, errAskRejected
		}
	}
	return withScope(ctx, scope), stores, turnContext, nil
}

func (s *Server) hydrateAnswer(w http.ResponseWriter, ctx context.Context, domain string, run answerRun, marks markResult, requested []string, capture bool, start time.Time) (answerData, map[string]string, error) {
	productIDs := slices.Concat(marks.Products, marks.Alternatives)
	if len(marks.Products) != 0 || capture {
		productIDs = append(productIDs, requested...)
	}
	cards, err := s.store.ProductCards(ctx, domain, productIDs, maxAnswerFeatures)
	if err := writeAnswerReadError(w, ctx, err); err != nil {
		return answerData{}, nil, err
	}
	docs, err := s.store.ChunkDocuments(ctx, requestScope(ctx), marks.Chunks)
	if err := writeAnswerReadError(w, ctx, err); err != nil {
		return answerData{}, nil, err
	}
	answer := buildMarkedAnswer(run, marks, cards, docs, domain)
	if err := writeAnswerTimeout(w, ctx, nil); err != nil {
		return answerData{}, nil, err
	}
	if slices.Contains(answer.Warnings, string(outcomeNoAnswer)) {
		obs.AgentAsk(ctx).Answer(run.Text, string(outcomeNoAnswer))
	}
	answer.Trace.MS = time.Since(start).Milliseconds()
	return answer, cards.Resolved, nil
}

func (s *Server) writeAnswerRunError(w http.ResponseWriter, ctx context.Context, err error) error {
	if timeout := writeAnswerTimeout(w, ctx, err); timeout != nil {
		return timeout
	}
	if err == nil {
		return nil
	}
	if errors.Is(err, errCompactionFailed) {
		s.warnAnswerFailure(ctx, "agent: conversation compaction failed", "compaction_failed", err)
		writeError(w, http.StatusBadGateway, "compaction_failed", "conversation could not be compacted within the model input budget")
		return err
	}
	if errors.Is(err, errResponseReplayRead) {
		return writeConversationError(w, ctx, err)
	}
	if errors.Is(err, errAnswerGraphRead) {
		return writeAnswerReadError(w, ctx, err)
	}
	kind, detail := classifyStreamError(err)
	s.warnAnswerFailure(ctx, "agent: answer failed", kind, err)
	writeError(w, http.StatusBadGateway, kind, detail)
	return err
}

func readAnswerBody(w http.ResponseWriter, r *http.Request) ([]byte, error) {
	if r.ContentLength > responseBodyCap {
		return nil, &http.MaxBytesError{Limit: responseBodyCap}
	}
	r.Body = http.MaxBytesReader(w, r.Body, responseBodyCap)
	return io.ReadAll(r.Body)
}

// A graph read can return an unrelated error after its context expires.
// errAnswerGraphRead marks graph reads that fail inside the agent run (replay
// rehydration), so they answer like every other graph read on the route.
var errAnswerGraphRead = errors.New("answer graph read failed")

func writeAnswerReadError(w http.ResponseWriter, ctx context.Context, err error) error {
	if timeout := writeAnswerTimeout(w, ctx, err); timeout != nil {
		return timeout
	}
	if err == nil {
		return nil
	}
	slog.Warn("agent: answer graph read failed", "err", err)
	writeError(w, http.StatusBadGateway, "hydration_error", "could not read graph data for the answer")
	return err
}

func writeAnswerTimeout(w http.ResponseWriter, ctx context.Context, err error) error {
	cause := ctx.Err()
	deadline, hasDeadline := ctx.Deadline()
	switch {
	case cause != nil:
	case hasDeadline && !time.Now().Before(deadline):
		cause = context.DeadlineExceeded
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		cause = err
	default:
		return nil
	}
	kind, detail := classifyStreamError(context.DeadlineExceeded)
	writeError(w, http.StatusGatewayTimeout, kind, detail)
	return cause
}

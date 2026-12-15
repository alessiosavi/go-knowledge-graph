package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/alessiosavi/go-knowledge-graph/internal/config"
	"github.com/alessiosavi/go-knowledge-graph/internal/conversation"
	"github.com/alessiosavi/go-knowledge-graph/internal/graph"
	"github.com/alessiosavi/go-knowledge-graph/internal/obs"
	"github.com/alessiosavi/go-knowledge-graph/internal/productobs"
	"github.com/alessiosavi/go-knowledge-graph/internal/vocabulary"
)

type answerHTTPRequest struct {
	Question    string              `json:"question"`
	Domain      string              `json:"domain"`
	Context     *answerHTTPContext  `json:"context"`
	Generation  *GenerationSettings `json:"generation"`
	MaxProducts json.RawMessage     `json:"max_products"`
}

type answerHTTPContext struct {
	ProductIDs []string          `json:"product_ids"`
	History    answerHTTPHistory `json:"history"`
}

type answerHTTPHistory []struct {
	Role string  `json:"role"`
	Text *string `json:"text"` // An explicitly empty string is a valid turn.
}

func (h *answerHTTPHistory) UnmarshalJSON(data []byte) error {
	// A repeated history field must decode without reusing earlier turns.
	type wireHistory answerHTTPHistory
	var turns wireHistory
	if err := json.Unmarshal(data, &turns); err != nil {
		return err
	}
	*h = answerHTTPHistory(turns)
	return nil
}

// AnswerHandler serves the domain-scoped structured answer route.
func (s *Server) AnswerHandler() http.Handler {
	answer := s.loggedHTTPAsk(obs.AgentRouteAnswer, "create", func(w *askHTTPWriter, r *http.Request) error {
		start := time.Now()
		if !s.answerEnabled() {
			writeError(w, http.StatusNotImplemented, "agent_disabled", "structured answers are not enabled on this server")
			return errAskRejected
		}
		var req answerHTTPRequest
		if !decodeAnswerRequest(w, r, &req) {
			return errAskRejected
		}
		log := obs.AgentAsk(r.Context())
		log.Question(req.Question, req.Domain)
		req.Context.logHistory(log, 0)
		req.Question = strings.TrimSpace(req.Question)
		switch {
		case req.Question == "":
			writeError(w, http.StatusBadRequest, "invalid_request", "question is required")
			return errAskRejected
		case req.Domain == "":
			writeError(w, http.StatusBadRequest, "invalid_request", "domain_required")
			return errAskRejected
		case !graph.ValidDomain(req.Domain):
			writeError(w, http.StatusBadRequest, "invalid_request", "invalid_domain")
			return errAskRejected
		}
		maxProducts, err := agentRequestLimit(req.MaxProducts, "max_products", config.MaxAnswerProducts)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
			return err
		}
		if err := req.Generation.validate(s.generationCapabilities()); err != nil {
			writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
			return err
		}

		result, err := s.executeHTTPAnswer(w, r.Context(), AnswerRequest{
			Question: req.Question, Domain: req.Domain, Generation: req.Generation, MaxProducts: maxProducts,
		}, req.Context, nil, start)
		if err != nil {
			return err
		}
		logAnswerProjection(log, result.answer, true)
		return writeJSON(w, http.StatusOK, result.answer)
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// net/http completes a non-flushed JSON reply only when the handler
		// returns, so the usage write must not run on the request goroutine.
		defer func() { go s.deprecatedRoutes.record(deprecatedAnswerRoute) }()
		w.Header().Set("Deprecation", "true")
		w.Header().Add("Link", `</v1/agent/responses>; rel="successor-version"`)
		answer.ServeHTTP(w, r)
	})
}

func (s *Server) answerEnabled() bool {
	return s.cfg.Agent.Enabled && s.cfg.Agent.AnswerEnabled
}

type answerHTTPResult struct {
	answer    AnswerResponse
	requested []string
	resolved  map[string]string
	scope     []string
	context   *AnswerContext
	seen      *seenIndex
}

func (s *Server) executeHTTPAnswer(w http.ResponseWriter, ctx context.Context, req AnswerRequest, input *answerHTTPContext, response *responseRunState, start time.Time) (answerHTTPResult, error) {
	ctx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	var state *responseConversation
	if response != nil {
		state = response.conversation
	}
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
	if response != nil && turnContext != nil {
		result.requested = turnContext.ProductIDs
	}
	if state != nil && len(state.requested) != 0 {
		result.requested = slices.Concat(state.requested, result.requested)
	}
	resolve := resolveMarks
	if response != nil {
		resolve = resolveResponseMarks
	}
	maxProducts := run.maxProducts
	if run.term != nil {
		run.Seen = run.term.projectionSeen(run.Seen)
		maxProducts = math.MaxInt
	}
	marks := resolve(run.Text, run.Seen, maxProducts)
	if run.term != nil {
		run.term.prepareMarks(&marks)
	}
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

func (s *Server) prepareAnswer(w http.ResponseWriter, ctx context.Context, domain string, input *answerHTTPContext, state *responseConversation) (context.Context, []string, *AnswerContext, error) {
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
	if turnContext != nil {
		obs.AgentAsk(ctx).ContextProducts(turnContext.ProductIDs)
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

func (s *Server) hydrateAnswer(w http.ResponseWriter, ctx context.Context, domain string, run answerRun, marks markResult, requested []string, capture bool, start time.Time) (AnswerResponse, map[string]string, error) {
	var cards graph.ProductCards
	var docs map[string]graph.ChunkDocument
	var err error
	switch {
	case run.term != nil && run.term.outcome == TermRetrievalFailed:
		// The domain binding has already been authorized for this request.
		cards.AsOf.Stores = []graph.StoreWatermark{{Store: run.term.store}}
	default:
		productIDs := slices.Concat(marks.Products, marks.Alternatives)
		if len(marks.Products) != 0 || capture {
			productIDs = append(productIDs, requested...)
		}
		cards, err = s.hydrateMarkedCards(ctx, domain, productIDs, run, &marks)
		if err := writeAnswerReadError(w, ctx, err); err != nil {
			return AnswerResponse{}, nil, err
		}
		scope := requestScope(ctx)
		if run.term != nil {
			scope = graph.Exact(domain)
		}
		docs, err = s.store.ChunkDocuments(ctx, scope, marks.Chunks)
		if err := writeAnswerReadError(w, ctx, err); err != nil {
			return AnswerResponse{}, nil, err
		}
		if run.term != nil {
			run.term.restrictPassageDocuments(docs)
		}
	}
	answer := buildMarkedAnswer(run, marks, cards, docs, domain)
	if err := writeAnswerTimeout(w, ctx, nil); err != nil {
		return AnswerResponse{}, nil, err
	}
	if slices.Contains(answer.Warnings, string(outcomeNoAnswer)) {
		obs.AgentAsk(ctx).Answer(run.Text, string(outcomeNoAnswer))
	}
	answer.Trace.MS = time.Since(start).Milliseconds()
	return answer, cards.Resolved, nil
}

type cardEligibilityStore interface {
	ProductCardsWithFeatureValues(context.Context, string, []string, int) (graph.ProductCards, map[string][]string, error)
}

func (s *Server) hydrateMarkedCards(ctx context.Context, domain string, ids []string, run answerRun, marks *markResult) (graph.ProductCards, error) {
	if run.term == nil || run.term.outcome != vocabulary.Resolved || len(marks.Products)+len(marks.Alternatives) == 0 {
		return s.store.ProductCards(ctx, domain, ids, maxAnswerFeatures)
	}
	store, ok := s.store.(cardEligibilityStore)
	if !ok {
		return graph.ProductCards{}, errors.New("agent store does not support term card eligibility")
	}
	cards, values, err := store.ProductCardsWithFeatureValues(ctx, domain, ids, maxAnswerFeatures)
	if err != nil {
		return graph.ProductCards{}, err
	}
	marks.filterProducts(func(id string) bool {
		card, found := cards.Cards[id]
		return found && card.Store == run.term.store && run.term.reading.Eligible(termProductRecord(card.Product, values[id]))
	})
	marks.capProducts(run.maxProducts)
	return cards, nil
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

func decodeAnswerRequest(w *askHTTPWriter, r *http.Request, dst *answerHTTPRequest) bool {
	// Enforce the limit on the entire body before validating its JSON.
	body, err := readAnswerBody(w, r)
	if err == nil {
		err = json.Unmarshal(body, dst)
	}
	if err != nil {
		w.writeDecodeError(err)
		return false
	}
	return true
}

// logHistory hashes the decoded caller-supplied turns in their original order.
func (c *answerHTTPContext) logHistory(log *obs.AgentAskLog, replayed int) {
	if !log.Enabled() {
		return
	}
	if c == nil || len(c.History) == 0 {
		log.History(0, replayed, "")
		return
	}
	history, _ := json.Marshal(c.History)
	digest := sha256.Sum256(history)
	log.History(len(c.History), replayed, hex.EncodeToString(digest[:]))
}

func (c *answerHTTPContext) validate(stores []string) (*AnswerContext, error) {
	if c == nil {
		return nil, nil
	}
	if len(c.ProductIDs) > 10 {
		return nil, errors.New("context accepts at most 10 product IDs")
	}
	for _, id := range c.ProductIDs {
		store, err := productobs.ImportIdentityPrefix(id)
		if err != nil || len(id) > productobs.MaxImportIdentityBytes || !slices.Contains(stores, store) {
			return nil, errors.New("context product IDs must have a valid store prefix bound to the domain and be at most 1 KiB")
		}
	}
	if len(c.History) > 6 {
		return nil, errors.New("context history accepts at most 6 turns")
	}
	conversation := &AnswerContext{ProductIDs: c.ProductIDs, History: make([]HistoryTurn, 0, len(c.History))}
	total := 0
	for _, turn := range c.History {
		if turn.Role != "user" && turn.Role != "assistant" {
			return nil, errors.New("context history roles must be user or assistant")
		}
		if turn.Text == nil {
			return nil, errors.New("context history text is required")
		}
		if utf8.RuneCountInString(*turn.Text) > 1000 {
			return nil, errors.New("context history text must be at most 1000 characters per turn")
		}
		total += len(*turn.Text)
		conversation.History = append(conversation.History, HistoryTurn{Role: turn.Role, Text: *turn.Text})
	}
	if total > 4<<10 {
		return nil, errors.New("context history text must be at most 4 KiB in total")
	}
	return conversation, nil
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

package agent

import (
	"context"
	"errors"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/alessiosavi/go-knowledge-graph/internal/conversation"
	"github.com/alessiosavi/go-knowledge-graph/internal/graph"
	"github.com/alessiosavi/go-knowledge-graph/internal/obs"
	"github.com/alessiosavi/go-knowledge-graph/internal/vocabulary"
)

// AnswerRequest is an in-process question scoped to one domain.
type AnswerRequest struct {
	Question    string              `json:"question"`
	Domain      string              `json:"domain"`
	Context     *AnswerContext      `json:"context,omitempty"`
	Generation  *GenerationSettings `json:"generation,omitempty"`
	MaxProducts int                 `json:"max_products,omitempty"`
}

// AnswerContext carries the caller's conversation from the same shop.
type AnswerContext struct {
	ProductIDs []string      `json:"product_ids,omitempty"`
	History    []HistoryTurn `json:"history,omitempty"`
}

type HistoryTurn = conversation.HistoryTurn

type answerOutcome string

const (
	outcomeAnswered        answerOutcome = "answered"
	outcomeNoAnswer        answerOutcome = "no_answer"
	outcomeFinalTurnFailed answerOutcome = "final_turn_failed"
	outcomeTruncated       answerOutcome = "truncated"
)

type answerRun struct {
	Text        string
	Outcome     answerOutcome
	BudgetFinal bool
	Seen        *seenIndex
	Steps       int
	Tools       []string
	maxProducts int
	term        *termTurn
}

type answerModeKey struct{}

// Presence in the loop context selects answer mode and carries its request-local state.
type answerLoopState struct {
	answerRun
	conversation *AnswerContext
	stores       []string
	responses    *responseRunState
	view         *askViewRun
}

func answerMode(ctx context.Context) *answerLoopState {
	state, _ := ctx.Value(answerModeKey{}).(*answerLoopState)
	return state
}

// runAnswer runs an in-process answer within its own deadline.
func (s *Server) runAnswer(ctx context.Context, req AnswerRequest, stores []string) (answerRun, error) {
	ctx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	return s.runStructuredAnswer(ctx, req, stores, nil, nil)
}

func (s *Server) runStructuredAnswer(ctx context.Context, req AnswerRequest, stores []string, responses *responseRunState, view *askViewRun) (answerRun, error) {
	if !graph.ValidDomain(req.Domain) && !(view != nil && req.Domain == "") {
		return answerRun{}, errors.New("a valid domain is required")
	}
	ask, err := normalizeAskQuestion(AskRequest{Question: req.Question, Domain: req.Domain, Generation: req.Generation}, s.generationCapabilities())
	if err != nil {
		return answerRun{}, err
	}
	if responses != nil {
		ask.Question = req.Question
	}
	// A non-nil empty list restricts chunk links even when the domain has no stores.
	if stores == nil && req.Domain != "" {
		stores = []string{}
	}
	maxProducts := s.cfg.Agent.AnswerProductLimit()
	if req.MaxProducts > 0 {
		maxProducts = min(maxProducts, req.MaxProducts)
	}
	state := &answerLoopState{
		answerRun:    answerRun{Seen: newSeenIndex(), Tools: []string{}, maxProducts: maxProducts},
		conversation: req.Context,
		stores:       stores,
		responses:    responses,
		view:         view,
	}
	ctx = ensureAnswerScope(ctx, req.Domain)
	var events askEvents
	if view != nil {
		events = view.events
	}
	_, err = s.runWithEvents(context.WithValue(ctx, answerModeKey{}, state), ask, events)
	if ctx.Err() != nil {
		err = ctx.Err()
	}
	if err != nil {
		return answerRun{}, err
	}
	if o := evalObservation(ctx); o != nil {
		o.AnswerText = state.Text
	}
	return state.answerRun, nil
}

func answerToolAllowed(name string) bool {
	switch name {
	case "search", "get_chunks", "list_documents", "get_product", "find_products", "list_features":
		return true
	default:
		return false
	}
}

var errAnswerToolUnavailable = errors.New("tool not available in answer mode")

func loopResponse(ctx context.Context, answer *answerLoopState, reply chatReply, evidence []EvidenceItem, steps int) AskResponse {
	outcome := outcomeAnswered
	switch {
	case strings.TrimSpace(reply.Content) == "":
		outcome = outcomeNoAnswer
	case reply.FinishReason == "length":
		outcome = outcomeTruncated
	}
	obs.AgentAsk(ctx).Answer(reply.Content, string(outcome))
	if answer == nil {
		return answerResponse(reply.Content, evidence, steps)
	}
	answer.Text = reply.Content
	answer.Steps = steps
	answer.Outcome = outcome
	return AskResponse{Steps: steps}
}

type answerResult struct {
	answer    AnswerResponse
	requested []string
	resolved  map[string]string
	scope     []string
	context   *AnswerContext
	seen      *seenIndex
}

func (s *Server) executeAnswer(ctx context.Context, req AnswerRequest, input *answerHTTPContext, response *responseRunState, start time.Time) (answerResult, *answerFailure) {
	ctx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	var state *responseConversation
	if response != nil {
		state = response.conversation
	}
	ctx, stores, turnContext, failure := s.prepareAnswer(ctx, req.Domain, input, state)
	if failure != nil {
		return answerResult{}, failure
	}
	req.Context = turnContext
	run, failure := s.runPreparedAnswer(ctx, req, stores, response)
	if failure != nil {
		return answerResult{}, failure
	}
	return s.finishAnswer(ctx, req, run, response, start)
}

func (s *Server) prepareAnswer(ctx context.Context, domain string, input *answerHTTPContext, state *responseConversation) (context.Context, []string, *AnswerContext, *answerFailure) {
	if s.store == nil {
		return ctx, nil, nil, classifyAnswerReadFailure(ctx, errors.New("graph store is unavailable"))
	}
	exists, stores, err := s.store.DomainStores(ctx, domain)
	if failure := classifyAnswerReadFailure(ctx, err); failure != nil {
		return ctx, nil, nil, failure
	}
	if !exists {
		if state != nil && state.parent != nil {
			return ctx, nil, nil, classifyConversationFailure(ctx, conversation.ErrNotFound)
		}
		return ctx, nil, nil, badAnswerRequest("invalid_request", "unknown_domain", errAskRejected)
	}
	turnContext, err := input.validate(stores)
	if err != nil {
		return ctx, nil, nil, badAnswerRequest("invalid_context", err.Error(), err)
	}
	if turnContext != nil {
		obs.AgentAsk(ctx).ContextProducts(turnContext.ProductIDs)
	}
	scope, err := s.resolveRequestScope(ctx, domain)
	if failure := classifyAnswerReadFailure(ctx, err); failure != nil {
		return ctx, nil, nil, failure
	}
	if state != nil && state.parent != nil {
		if !responseScopeContains(scope, state.parent.AuthorizationScope) {
			return ctx, nil, nil, classifyConversationFailure(ctx, conversation.ErrNotFound)
		}
		if state.requestedUser != "" && state.requestedUser != state.user {
			return ctx, nil, nil, badAnswerRequest("invalid_request", "user must match the conversation", errAskRejected)
		}
	}
	return withScope(ctx, scope), stores, turnContext, nil
}

func (s *Server) runPreparedAnswer(ctx context.Context, req AnswerRequest, stores []string, response *responseRunState) (answerRun, *answerFailure) {
	run, err := s.runStructuredAnswer(ctx, req, stores, response, nil)
	if failure := s.classifyAnswerRunFailure(ctx, err); failure != nil {
		return answerRun{}, failure
	}
	return run, nil
}

func (s *Server) finishAnswer(ctx context.Context, req AnswerRequest, run answerRun, response *responseRunState, start time.Time) (answerResult, *answerFailure) {
	result := answerResult{scope: requestScope(ctx).Domains, context: req.Context, seen: run.Seen}
	var capture bool
	if response != nil {
		state := response.conversation
		result.requested = responseRequestedProducts(state, req.Context)
		capture = state != nil && state.save
	}
	marks := run.resolveMarks(response != nil)

	var cards graph.ProductCards
	var docs map[string]graph.ChunkDocument
	var err error
	switch {
	case run.term != nil && run.term.outcome == TermRetrievalFailed:
		// The domain binding has already been authorized for this request.
		cards.AsOf.Stores = []graph.StoreWatermark{{Store: run.term.store}}
	case run.term != nil && run.term.outcome == vocabulary.Ask:
		cards, docs = run.term.askCards, run.term.askDocs
	default:
		productIDs := slices.Concat(marks.Products, marks.Alternatives)
		if len(marks.Products) != 0 || capture {
			productIDs = append(productIDs, result.requested...)
		}
		cards, err = s.hydrateMarkedCards(ctx, req.Domain, productIDs, run, &marks)
		if failure := classifyAnswerReadFailure(ctx, err); failure != nil {
			return answerResult{}, failure
		}
		scope := requestScope(ctx)
		if run.term != nil {
			scope = graph.Exact(req.Domain)
		}
		docs, err = s.store.ChunkDocuments(ctx, scope, marks.Chunks)
		if failure := classifyAnswerReadFailure(ctx, err); failure != nil {
			return answerResult{}, failure
		}
		if run.term != nil {
			run.term.restrictPassageDocuments(docs)
		}
	}
	answer := buildMarkedAnswer(run, marks, cards, docs, req.Domain)
	if failure := classifyAnswerTimeout(ctx, nil); failure != nil {
		return answerResult{}, failure
	}
	if slices.Contains(answer.Warnings, string(outcomeNoAnswer)) {
		obs.AgentAsk(ctx).Answer(run.Text, string(outcomeNoAnswer))
	}
	answer.Trace.MS = time.Since(start).Milliseconds()
	result.answer, result.resolved = answer, cards.Resolved
	return result, nil
}

// resolveMarks updates Seen for rendering verified excerpts. finishAnswer
// saves the full index first for conversation capture.
func (run *answerRun) resolveMarks(responses bool) markResult {
	maxProducts := run.maxProducts
	if run.term != nil {
		run.Seen = run.term.projectionSeen(run.Seen)
		maxProducts = math.MaxInt
	}
	marks := resolveAnswerMarks(run.Text, run.Seen, maxProducts, responses)
	if run.term != nil {
		run.term.prepareMarks(&marks)
	}
	return marks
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

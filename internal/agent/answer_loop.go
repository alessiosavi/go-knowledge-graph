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

// answerRequest is an in-process question scoped to one domain.
type answerRequest struct {
	Question    string
	Domain      string
	Context     *AnswerContext
	Generation  *GenerationSettings
	MaxProducts int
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
	date        *time.Time
	opened      map[string]int // Product records the model read, by the first tool round that gave each.
	carried     []string       // Products known before the first tool call.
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

func (s *Server) runStructuredAnswer(ctx context.Context, req answerRequest, stores []string, responses *responseRunState, view *askViewRun) (answerRun, error) {
	if !graph.ValidDomain(req.Domain) && !(view != nil && req.Domain == "") {
		return answerRun{}, errors.New("a valid domain is required")
	}
	ask, err := normalizeAskQuestion(AskRequest{Question: req.Question, Domain: req.Domain, Generation: req.Generation}, s.generationCapabilities())
	if err != nil {
		return answerRun{}, err
	}
	ask.Question = req.Question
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
	ctx = s.captureResponseDate(ensureAnswerScope(ctx, req.Domain))
	today := ctx.Value(responseDateKey{}).(time.Time)
	state.date = &today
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
	answer    answerData
	requested []string
	resolved  map[string]string
	scope     []string
	context   *AnswerContext
	seen      *seenIndex
}

func (s *Server) executeAnswer(ctx context.Context, req answerRequest, input *responseHTTPContext, response *responseRunState, start time.Time) (answerResult, *answerFailure) {
	ctx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	ctx, stores, turnContext, failure := s.prepareAnswer(ctx, req.Domain, input, response.conversation)
	if failure != nil {
		return answerResult{}, failure
	}
	req.Context = turnContext
	run, err := s.runStructuredAnswer(ctx, req, stores, response, nil)
	if failure := s.classifyAnswerRunFailure(ctx, err); failure != nil {
		return answerResult{}, failure
	}
	return s.finishAnswer(ctx, req, run, response, start)
}

func (s *Server) prepareAnswer(ctx context.Context, domain string, input *responseHTTPContext, state *responseConversation) (context.Context, []string, *AnswerContext, *answerFailure) {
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

func (s *Server) finishAnswer(ctx context.Context, req answerRequest, run answerRun, response *responseRunState, start time.Time) (answerResult, *answerFailure) {
	result := answerResult{scope: requestScope(ctx).Domains, context: req.Context, seen: run.Seen}
	state := response.conversation
	result.requested = responseRequestedProducts(state, req.Context)
	capture := state != nil && state.save
	marks := run.resolveMarks()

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
	run.withholdUnopenedCards(ctx, &marks, result.requested, cards)
	eventDatesUnavailable := run.date != nil && s.withholdEventCards(ctx, *run.date, &marks, cards)
	marks.capProducts(run.maxProducts)
	answer := buildMarkedAnswer(run, marks, cards, docs, req.Domain)
	if failure := classifyAnswerTimeout(ctx, nil); failure != nil {
		return answerResult{}, failure
	}
	if eventDatesUnavailable {
		answer.Warnings = append(answer.Warnings, "event_dates_unavailable")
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
func (run *answerRun) resolveMarks() markResult {
	if run.term != nil {
		run.Seen = run.term.projectionSeen(run.Seen)
	}
	// Eligibility and date checks can remove cards before the shared cap.
	candidates := run.maxProducts + eventCardSlack
	if run.term != nil {
		candidates = math.MaxInt
	}
	marks := resolveAnswerMarks(run.Text, run.Seen, candidates)
	if run.term != nil {
		run.term.prepareMarks(&marks)
	}
	return marks
}

// recordOpened notes the tool round that first gave the model a product record.
func (run *answerRun) recordOpened(productID string, round int) {
	if _, ok := run.opened[productID]; ok {
		return
	}
	if run.opened == nil {
		run.opened = make(map[string]int)
	}
	run.opened[productID] = round
}

// withholdUnopenedCards drops cards of products whose record the model did not
// read. A run that read no record marks products from a search list, often to
// say that none of them is what the shopper asked for, so it loses them all. A
// run that read a record loses only those its reply does not name: their marker
// stands beside something else. Products on screen or known from the stored
// conversation keep their cards. Term turns have their own stricter filter.
func (run *answerRun) withholdUnopenedCards(ctx context.Context, marks *markResult, requested []string, cards graph.ProductCards) {
	if run.term != nil {
		return
	}
	var reply map[string]bool
	withheld := func(id string) bool {
		if _, ok := run.opened[id]; ok || slices.Contains(run.carried, id) || slices.ContainsFunc(requested, func(alias string) bool {
			return alias == id || cards.Resolved[alias] == id
		}) {
			return false
		}
		if len(run.opened) == 0 {
			return true
		}
		if reply == nil {
			reply = productNameWords(marks.summary(run.Text))
		}
		card, found := cards.Cards[id]
		return found && !namesProduct(reply, card.Title)
	}
	marked := len(marks.Products) + len(marks.Alternatives)
	marks.Products = slices.DeleteFunc(marks.Products, withheld)
	marks.Alternatives = slices.DeleteFunc(marks.Alternatives, withheld)
	recordWithheldUnopenedCards(ctx, marked-len(marks.Products)-len(marks.Alternatives))
}

func productNameWords(text string) map[string]bool {
	words := make(map[string]bool)
	for _, word := range graph.ProductSearchTokens(graph.FoldProductSearchText(text)) {
		words[word] = true
	}
	return words
}

// namesProduct reports whether the reply holds more than half of the title's words.
func namesProduct(reply map[string]bool, title string) bool {
	words := productNameWords(title)
	common := 0
	for word := range words {
		if reply[word] {
			common++
		}
	}
	return len(words) == 0 || 2*common > len(words)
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
	return cards, nil
}

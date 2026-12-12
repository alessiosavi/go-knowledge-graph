package agent

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/alessiosavi/go-knowledge-graph/internal/conversation"
	"github.com/alessiosavi/go-knowledge-graph/internal/graph"
	"github.com/alessiosavi/go-knowledge-graph/internal/obs"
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
}

type answerModeKey struct{}

// Presence in the loop context selects answer mode and carries its request-local state.
type answerLoopState struct {
	answerRun
	references   []responsePromptProduct
	conversation *AnswerContext
	stores       []string
	responses    *responseRunState
}

func answerMode(ctx context.Context) *answerLoopState {
	state, _ := ctx.Value(answerModeKey{}).(*answerLoopState)
	return state
}

// runAnswer runs an in-process answer within its own deadline.
func (s *Server) runAnswer(ctx context.Context, req AnswerRequest, stores []string) (answerRun, error) {
	ctx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	return s.runStructuredAnswer(ctx, req, stores, nil)
}

func (s *Server) runStructuredAnswer(ctx context.Context, req AnswerRequest, stores []string, responses *responseRunState) (answerRun, error) {
	if !graph.ValidDomain(req.Domain) {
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
	if stores == nil {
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
	}
	state.Seen.question = graph.ProductSearchTokens(graph.FoldProductSearchText(req.Question))
	ctx = ensureAnswerScope(ctx, req.Domain)
	_, err = s.runWithEvents(context.WithValue(ctx, answerModeKey{}, state), ask, askEvents{})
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

func staticAuthFailure(err error) bool {
	var provider *providerError
	return errors.As(err, &provider) && (provider.status == http.StatusUnauthorized || provider.status == http.StatusForbidden)
}

func loopResponse(ctx context.Context, answer *answerLoopState, reply chatReply, evidence []EvidenceItem, steps int) AskResponse {
	if e := evidenceFor(ctx); e != nil {
		reply.Content = e.validate(ctx, reply.Content, answer != nil)
	}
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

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
	"strings"
	"time"
	"unicode/utf8"

	"github.com/alessiosavi/go-knowledge-graph/internal/config"
	"github.com/alessiosavi/go-knowledge-graph/internal/graph"
	"github.com/alessiosavi/go-knowledge-graph/internal/obs"
	"github.com/alessiosavi/go-knowledge-graph/internal/productobs"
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
	return s.loggedHTTPAsk(obs.AgentRouteAnswer, func(w http.ResponseWriter, r *http.Request) error {
		start := time.Now()
		if !s.answerEnabled() {
			writeError(w, http.StatusNotImplemented, "agent_disabled", "structured answers are not enabled on this server")
			return errAskRejected
		}
		var req answerHTTPRequest
		ok := decodeAnswerRequest(w, r, &req)
		log := obs.AgentAsk(r.Context())
		log.Question(req.Question, req.Domain)
		if !ok {
			return errAskRejected
		}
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
		var maxProducts int
		if req.MaxProducts != nil {
			if err := json.Unmarshal(req.MaxProducts, &maxProducts); err != nil || maxProducts < 1 || maxProducts > config.MaxAnswerProducts {
				writeError(w, http.StatusBadRequest, "invalid_request", fmt.Sprintf("max_products must be an integer between 1 and %d", config.MaxAnswerProducts))
				return errAskRejected
			}
		}
		if err := req.Generation.validate(s.generationCapabilities()); err != nil {
			writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
			return err
		}

		ctx, cancel := context.WithTimeout(r.Context(), s.timeout)
		defer cancel()
		ctx, stores, conversation, err := s.prepareAnswer(w, ctx, req.Domain, req.Context)
		if err != nil {
			return err
		}

		run, err := s.runAnswer(ctx, AnswerRequest{
			Question: req.Question, Domain: req.Domain, Context: conversation, Generation: req.Generation, MaxProducts: maxProducts,
		}, stores)
		if err := writeAnswerRunError(w, ctx, err); err != nil {
			return err
		}
		answer, _, err := s.hydrateAnswer(w, ctx, req.Domain, run, nil, start)
		if err != nil {
			return err
		}
		return writeJSON(w, http.StatusOK, answer)
	})
}

func (s *Server) answerEnabled() bool {
	return s.cfg.Agent.Enabled && s.cfg.Agent.AnswerEnabled
}

func (s *Server) prepareAnswer(w http.ResponseWriter, ctx context.Context, domain string, input *answerHTTPContext) (context.Context, []string, *AnswerContext, error) {
	if s.store == nil {
		return ctx, nil, nil, writeAnswerReadError(w, ctx, errors.New("graph store is unavailable"))
	}
	exists, stores, err := s.store.DomainStores(ctx, domain)
	if err := writeAnswerReadError(w, ctx, err); err != nil {
		return ctx, nil, nil, err
	}
	if !exists {
		writeError(w, http.StatusBadRequest, "invalid_request", "unknown_domain")
		return ctx, nil, nil, errAskRejected
	}
	conversation, err := input.validate(stores)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_context", err.Error())
		return ctx, nil, nil, err
	}
	scope, err := s.resolveRequestScope(ctx, domain)
	if err := writeAnswerReadError(w, ctx, err); err != nil {
		return ctx, nil, nil, err
	}
	return withScope(ctx, scope), stores, conversation, nil
}

func (s *Server) hydrateAnswer(w http.ResponseWriter, ctx context.Context, domain string, run answerRun, requested []string, start time.Time) (AnswerResponse, map[string]string, error) {
	marks := resolveMarks(run.Text, run.Seen, run.maxProducts)
	productIDs := slices.Concat(marks.Products, marks.Alternatives)
	if len(marks.Products) != 0 {
		productIDs = append(productIDs, requested...)
	}
	cards, err := s.store.ProductCards(ctx, domain, productIDs, maxAnswerFeatures)
	if err := writeAnswerReadError(w, ctx, err); err != nil {
		return AnswerResponse{}, nil, err
	}
	docs, err := s.store.ChunkDocuments(ctx, requestScope(ctx), marks.Chunks)
	if err := writeAnswerReadError(w, ctx, err); err != nil {
		return AnswerResponse{}, nil, err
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

func writeAnswerRunError(w http.ResponseWriter, ctx context.Context, err error) error {
	if timeout := writeAnswerTimeout(w, ctx, err); timeout != nil {
		return timeout
	}
	if err == nil {
		return nil
	}
	slog.WarnContext(ctx, "agent: answer failed", "err", err)
	kind, detail := classifyStreamError(err)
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

func decodeAnswerRequest(w http.ResponseWriter, r *http.Request, dst *answerHTTPRequest) bool {
	// Enforce the limit on the entire body before validating its JSON.
	body, err := readAnswerBody(w, r)
	if err == nil {
		err = json.Unmarshal(body, dst)
	}
	if err != nil {
		writeAgentRequestDecodeError(w, err)
		return false
	}
	return true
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

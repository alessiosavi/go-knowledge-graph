package agent

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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

		result, failure := s.executeAnswer(r.Context(), AnswerRequest{
			Question: req.Question, Domain: req.Domain, Generation: req.Generation, MaxProducts: maxProducts,
		}, req.Context, nil, start)
		if failure != nil {
			return writeAnswerFailure(w, failure)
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

func writeAnswerFailure(w http.ResponseWriter, failure *answerFailure) error {
	writeError(w, failure.status, failure.kind, failure.detail)
	return failure.cause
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

package agent

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/alessiosavi/go-knowledge-graph/internal/config"
	"github.com/alessiosavi/go-knowledge-graph/internal/graph"
	"github.com/alessiosavi/go-knowledge-graph/internal/obs"
)

type responseHTTPRequest struct {
	Input              string               `json:"input"`
	Domain             string               `json:"domain"`
	Instructions       string               `json:"instructions"`
	InstructionsMode   *instructionsMode    `json:"instructions_mode"`
	Context            *responseHTTPContext `json:"context"`
	Include            []string             `json:"include"`
	Store              json.RawMessage      `json:"store"`
	PreviousResponseID json.RawMessage      `json:"previous_response_id"`
	User               json.RawMessage      `json:"user"`
	MaxProducts        json.RawMessage      `json:"max_products"`
	MaxToolCalls       json.RawMessage      `json:"max_tool_calls"`
	Generation         *responseGeneration  `json:"generation"`
}

// These defined types use the strict decoder without the v1 unmarshaling methods.
type responseGeneration GenerationSettings
type responseHTTPHistory answerHTTPHistory

type responseHTTPContext struct {
	ProductIDs []string            `json:"product_ids"`
	History    responseHTTPHistory `json:"history"`
}

func (c *responseHTTPContext) answerContext() *answerHTTPContext {
	if c == nil {
		return nil
	}
	return &answerHTTPContext{ProductIDs: c.ProductIDs, History: answerHTTPHistory(c.History)}
}

var responseUserKey = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,128}$`)

// ResponsesHandler serves the stateless, domain-scoped Responses route.
func (s *Server) ResponsesHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		started := time.Now()
		request, ok := obs.ResponseRequestFrom(r.Context())
		if !ok {
			// The eval runner invokes the handler directly, outside the REST mux.
			request = obs.ResponseRequest{ID: obs.NewAgentResponseID(), Caller: "direct"}
			r = r.WithContext(obs.WithResponseRequest(r.Context(), request))
		}
		w.Header().Set(obs.AskIDHeader, request.ID)
		if !s.answerEnabled() {
			writeError(w, http.StatusNotImplemented, "agent_disabled", "structured answers are not enabled on this server")
			return
		}
		req, ok := decodeResponseRequest(w, r)
		if !ok {
			return
		}
		if err := req.validate(s.generationCapabilities()); err != nil {
			writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
			return
		}
		if bytes.Equal(req.Store, []byte("true")) {
			writeError(w, http.StatusBadRequest, "store_unavailable", "responses are stateless in this release")
			return
		}
		includes, err := parseResponseIncludes(req.Include)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid_include", err.Error())
			return
		}
		maxProducts, err := responseLimit(req.MaxProducts, "max_products", config.MaxAnswerProducts)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
			return
		}
		maxToolCalls, err := responseLimit(req.MaxToolCalls, "max_tool_calls", s.cfg.Agent.ResponseToolCallLimit())
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
			return
		}

		ctx, cancel := context.WithTimeout(r.Context(), s.timeout)
		defer cancel()
		ctx, stores, conversation, ok := s.prepareAnswer(w, ctx, req.Domain, req.Context.answerContext())
		if !ok {
			return
		}
		state := responseRunState{instructions: req.Instructions, maxToolCalls: maxToolCalls}
		if req.InstructionsMode != nil {
			state.instructionsMode = *req.InstructionsMode
		}
		if includes["usage"] {
			state.usage = new(responseUsage)
		}
		if includes["tool_calls"] {
			state.calls = []EvidenceItem{}
		}
		run, err := s.runStructuredAnswer(ctx, AnswerRequest{
			Question: req.Input, Domain: req.Domain, Context: conversation, Generation: (*GenerationSettings)(req.Generation), MaxProducts: maxProducts,
		}, stores, &state)
		if writeAnswerRunError(w, ctx, err) {
			return
		}
		var requested []string
		if conversation != nil {
			requested = conversation.ProductIDs
		}
		answer, resolved, ok := s.hydrateAnswer(w, ctx, req.Domain, run, requested, started)
		if !ok {
			return
		}
		var conversationID [12]byte
		rand.Read(conversationID[:])
		writeJSON(w, http.StatusOK, projectResponse(answer, request.ID, "conv_"+hex.EncodeToString(conversationID[:]), started.Unix(),
			requested, resolved, includes, state))
	})
}

func decodeResponseRequest(w http.ResponseWriter, r *http.Request) (responseHTTPRequest, bool) {
	var req responseHTTPRequest
	body, err := readAnswerBody(w, r)
	if err != nil {
		writeAgentRequestDecodeError(w, err)
		return req, false
	}
	body = bytes.TrimSpace(body)
	if len(body) == 0 || body[0] != '{' {
		writeError(w, http.StatusBadRequest, "invalid_request", "request must contain one JSON object")
		return req, false
	}
	if err := jsonv2.Unmarshal(body, &req, jsonv2.RejectUnknownMembers(true)); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return req, false
	}
	return req, true
}

func (r responseHTTPRequest) validate(caps generationCapabilities) error {
	switch {
	case strings.TrimSpace(r.Input) == "" || utf8.RuneCountInString(r.Input) > 8000:
		return errors.New("input must be a nonblank string of at most 8000 characters")
	case r.Domain == "":
		return errors.New("domain_required")
	case !graph.ValidDomain(r.Domain):
		return errors.New("invalid_domain")
	case len(r.Instructions) > maxCallerInstructionsBytes:
		return fmt.Errorf("instructions may be at most %d bytes", maxCallerInstructionsBytes)
	case r.InstructionsMode != nil && *r.InstructionsMode != instructionsAppend && *r.InstructionsMode != instructionsReplace:
		return errors.New("instructions_mode must be append or replace")
	case r.PreviousResponseID != nil:
		return errors.New("previous_response_id is not supported yet")
	case r.Store != nil && !bytes.Equal(r.Store, []byte("true")) && !bytes.Equal(r.Store, []byte("false")):
		return errors.New("store must be a boolean")
	}
	if r.User != nil {
		var user string
		if err := json.Unmarshal(r.User, &user); err != nil || !responseUserKey.MatchString(user) {
			return errors.New("user must be 1 to 128 characters from A-Z, a-z, 0-9, '.', '_', ':' or '-'")
		}
	}
	return (*GenerationSettings)(r.Generation).validate(caps)
}

func responseLimit(raw json.RawMessage, field string, cap int) (int, error) {
	if raw == nil {
		return cap, nil
	}
	var limit int
	if err := json.Unmarshal(raw, &limit); err != nil || limit < 1 || limit > cap {
		return 0, fmt.Errorf("%s must be an integer between 1 and %d", field, cap)
	}
	return limit, nil
}

package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/alessiosavi/go-knowledge-graph/internal/config"
	"github.com/alessiosavi/go-knowledge-graph/internal/graph"
	"github.com/alessiosavi/go-knowledge-graph/internal/obs"
	"github.com/alessiosavi/go-knowledge-graph/internal/productobs"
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

	previousID string
	userKey    string
}

// Decode generation settings with the strict decoder without custom unmarshaling.
type responseGeneration GenerationSettings
type responseHTTPHistory []struct {
	Role string  `json:"role"`
	Text *string `json:"text"` // An explicitly empty string is a valid turn.
}

type responseHTTPContext struct {
	ProductIDs []string            `json:"product_ids"`
	History    responseHTTPHistory `json:"history"`
}

func (c *responseHTTPContext) validate(stores []string) (*AnswerContext, error) {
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

var responseUserKey = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,128}$`)

// ResponseCreateWindow bounds a state-enabled create from handler entry.
// Allow five seconds beyond the agent timeout for hydration and commit.
func ResponseCreateWindow(cfg config.AgentConfig) time.Duration {
	return responseCreateWindow(agentTimeout(cfg))
}

func responseCreateWindow(timeout time.Duration) time.Duration {
	return timeout + min(5*time.Second, time.Duration(math.MaxInt64)-timeout)
}

// ResponsesHandler creates a domain-scoped response.
func (s *Server) ResponsesHandler() http.Handler {
	return s.loggedHTTPAsk(obs.AgentRouteResponses, func(w http.ResponseWriter, r *http.Request) error {
		started := time.Now()
		if !s.answerEnabled() {
			writeError(w, http.StatusNotImplemented, "agent_disabled", "structured answers are not enabled on this server")
			return errAskRejected
		}
		req, ok := decodeResponseRequest(w, r)
		log := obs.AgentAsk(r.Context())
		log.Question(req.Input, req.Domain)
		if !ok {
			return errAskRejected
		}
		if err := req.validate(s.generationCapabilities(), s.conversations != nil); err != nil {
			writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
			return err
		}
		if s.conversations == nil && bytes.Equal(req.Store, []byte("true")) {
			writeError(w, http.StatusBadRequest, "store_unavailable", "responses are stateless in this release")
			return errAskRejected
		}
		includes, err := parseResponseIncludes(req.Include)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid_include", err.Error())
			return err
		}
		maxProducts, err := agentRequestLimit(req.MaxProducts, "max_products", config.MaxAnswerProducts)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
			return err
		}
		maxToolCalls, err := agentRequestLimit(req.MaxToolCalls, "max_tool_calls", s.cfg.Agent.ResponseToolCallLimit())
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
			return err
		}

		state := responseRunState{instructions: req.Instructions, maxToolCalls: maxToolCalls}
		if req.InstructionsMode != nil {
			state.instructionsMode = *req.InstructionsMode
		}
		ctx := r.Context()
		if s.conversations != nil {
			unattested := unattestedResponseCaller(r)
			if unattested && (req.previousID != "" || string(req.Store) != "false") {
				return rejectUnattestedResponseCaller(w)
			}
			var cancel context.CancelFunc
			deadline := time.Now().Add(s.timeout)
			if !unattested && req.previousID == "" && (req.userKey != "" || string(req.Store) != "false") {
				// Include body decoding in a stored or forgettable first turn.
				if limit := started.Add(responseCreateWindow(s.timeout)); limit.Before(deadline) {
					deadline = limit
				}
			}
			ctx, cancel = context.WithDeadline(ctx, deadline)
			defer cancel()
			if !unattested {
				if err := s.prepareResponseConversation(w, ctx, req, &state, started); err != nil {
					return err
				}
			}
		}
		saving := state.conversation != nil && state.conversation.save
		if saving || includes["usage"] {
			state.usage = new(responseUsage)
		}
		if saving || includes["tool_calls"] {
			state.calls = []EvidenceItem{}
		}
		result, err := s.executeHTTPAnswer(w, ctx, answerRequest{
			Question: req.Input, Domain: req.Domain, Generation: (*GenerationSettings)(req.Generation), MaxProducts: maxProducts,
		}, req.Context, &state, started)
		if err != nil {
			return err
		}
		return s.writeCreatedResponse(w, ctx, req, result, state, includes, started)
	})
}

func decodeResponseRequest(w http.ResponseWriter, r *http.Request) (responseHTTPRequest, bool) {
	var req responseHTTPRequest
	body, err := readAnswerBody(w, r)
	if err != nil {
		writeAgentRequestDecodeError(w, err)
		return req, false
	}
	if jsontext.Value(body).Kind() != jsontext.KindBeginObject {
		writeError(w, http.StatusBadRequest, "invalid_request", "request must contain one JSON object")
		return req, false
	}
	if err := jsonv2.Unmarshal(body, &req, jsonv2.RejectUnknownMembers(true)); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return req, false
	}
	if err := rejectResponseNulls(body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return req, false
	}
	return req, true
}

// Every Responses input field and array element is non-nullable.
func rejectResponseNulls(body []byte) error {
	if !bytes.Contains(body, []byte("null")) {
		return nil
	}
	decoder := jsontext.NewDecoder(bytes.NewBuffer(body))
	for {
		token, err := decoder.ReadToken()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		if token.Kind() == jsontext.KindNull {
			return fmt.Errorf("%s must not be null", decoder.StackPointer())
		}
	}
}

func (r *responseHTTPRequest) validate(caps generationCapabilities, stateEnabled bool) error {
	switch {
	case strings.TrimSpace(r.Input) == "" || utf8.RuneCountInString(r.Input) > 8000:
		return errors.New("input must be a nonblank string of at most 8000 characters")
	case r.Domain == "":
		return errors.New("domain_required")
	case !graph.ValidDomain(r.Domain):
		return errors.New("invalid_domain")
	}
	if err := validateCallerInstructions(r.Instructions, r.InstructionsMode); err != nil {
		return err
	}
	switch {
	case r.PreviousResponseID != nil && !stateEnabled:
		return errors.New("previous_response_id is not supported yet")
	case r.Store != nil && !bytes.Equal(r.Store, []byte("true")) && !bytes.Equal(r.Store, []byte("false")):
		return errors.New("store must be a boolean")
	}
	if r.PreviousResponseID != nil {
		if err := json.Unmarshal(r.PreviousResponseID, &r.previousID); err != nil || strings.TrimSpace(r.previousID) == "" {
			return errors.New("previous_response_id must be a nonblank string")
		}
	}
	if r.User != nil {
		if err := json.Unmarshal(r.User, &r.userKey); err != nil || !responseUserKey.MatchString(r.userKey) {
			return errors.New("user must be 1 to 128 characters from A-Z, a-z, 0-9, '.', '_', ':' or '-'")
		}
	}
	return (*GenerationSettings)(r.Generation).validate(caps)
}

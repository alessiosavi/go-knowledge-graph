package agent

import (
	"context"
	"encoding/json"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/alessiosavi/go-knowledge-graph/internal/graph"
	"github.com/alessiosavi/go-knowledge-graph/internal/obs"
)

var errAskRejected = errors.New("agent request rejected")

func (s *Server) startHTTPAsk(w http.ResponseWriter, r *http.Request, route string) (*http.Request, *obs.AgentAskLog) {
	ctx := r.Context()
	log := obs.AgentAsk(ctx)
	if log == nil {
		ctx, log = obs.StartAgentAsk(ctx, s.cfg, route)
	}
	w.Header().Set(obs.AgentAskIDHeader, log.ID)
	return r.WithContext(ctx), log
}

type askHTTPWriter struct {
	http.ResponseWriter
	kind, delivery, failureClass string
	status                       int
	decodeFailed                 bool
	writeErr                     error
}

func (w *askHTTPWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *askHTTPWriter) WriteHeader(status int) {
	if w.status == 0 && status >= 200 {
		w.status = status
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *askHTTPWriter) Write(body []byte) (int, error) {
	n, err := w.ResponseWriter.Write(body)
	if err != nil && w.delivery == "json" {
		w.writeErr = errors.Join(obs.ErrAgentClientWrite, err)
	}
	return n, err
}

func (w *askHTTPWriter) finish(ctx context.Context, log *obs.AgentAskLog, route string, err error) {
	if w.writeErr != nil {
		err = w.writeErr
	}
	if route == obs.AgentRouteAsk || route == obs.AgentRouteAskStream {
		if o := evalObservation(ctx); o != nil {
			o.Err = err
		}
	}
	if w.decodeFailed {
		return
	}
	failure := w.failureClass
	switch {
	case errors.Is(err, obs.ErrAgentClientWrite):
		failure = "client_write_error"
	case failure == "" && err != nil:
		switch {
		case errors.Is(err, context.Canceled):
			failure = "canceled"
		default:
			failure, _ = classifyStreamError(err)
		}
	}
	log.Kind(w.kind)
	log.HTTP(w.status, failure)
	log.Delivery(w.delivery)
	log.Finish(ctx, err)
}

func (s *Server) loggedHTTPAsk(route, kind string, serve func(*askHTTPWriter, *http.Request) error) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r, log := s.startHTTPAsk(w, r, route)
		writer := &askHTTPWriter{ResponseWriter: w, kind: kind, delivery: "json"}
		writer.finish(r.Context(), log, route, serve(writer, r))
	})
}

// errorBody is the JSON error shape shared with the REST surface.
type errorBody struct {
	Error  string `json:"error"`
	Detail string `json:"detail"`
}

func writeJSON(w http.ResponseWriter, code int, v any) error {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	return json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, code int, kind, detail string) {
	writeClassifiedError(w, code, kind, errorBody{Error: kind, Detail: detail})
}

func writeClassifiedError(w http.ResponseWriter, code int, kind string, body any) {
	if ask, ok := w.(*askHTTPWriter); ok {
		ask.failureClass = kind
	}
	writeJSON(w, code, body)
}

// decodeAgentRequest reads the first JSON value for the ask handlers.
func decodeAgentRequest(w *askHTTPWriter, r *http.Request, dst any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, responseBodyCap)
	if err := json.NewDecoder(r.Body).Decode(dst); err != nil {
		w.writeDecodeError(err)
		return false
	}
	return true
}

func (w *askHTTPWriter) writeDecodeError(err error) {
	if isTooLarge(err) {
		w.rejectBody(http.StatusRequestEntityTooLarge, "body_too_large", "request body exceeds the agent limit")
		return
	}
	w.rejectBody(http.StatusBadRequest, "invalid_json", err.Error())
}

func (w *askHTTPWriter) rejectBody(status int, class, detail string) {
	w.decodeFailed = true
	writeError(w, status, class, detail)
}

// decodeAskQuestion decodes and validates the ask request body, writing the
// JSON error response itself when the request is unusable.
func (s *Server) decodeAskQuestion(w *askHTTPWriter, r *http.Request) (AskRequest, *answerHTTPContext, bool) {
	var body struct {
		AskRequest
		Instructions     json.RawMessage `json:"instructions"`
		InstructionsMode json.RawMessage `json:"instructions_mode"`
		Context          json.RawMessage `json:"context"`
	}
	if !decodeAgentRequest(w, r, &body) {
		return AskRequest{}, nil, false
	}
	log := obs.AgentAsk(r.Context())
	log.Question(body.Question, body.Domain)
	req, err := normalizeAskQuestion(body.AskRequest, s.generationCapabilities())
	if err == nil {
		err = s.decodeAskInstructions(&req, body.Instructions, body.InstructionsMode)
	}
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return AskRequest{}, nil, false
	}
	log.Instructions(string(req.instructionsMode), req.instructions)
	input, err := s.decodeAskContext(body.Context)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return AskRequest{}, nil, false
	}
	input.logHistory(log, 0)
	return req, input, true
}

func (s *Server) decodeAskInstructions(req *AskRequest, instructions, mode json.RawMessage) error {
	var text string
	if err := decodeAskField(instructions, "instructions", &text); err != nil {
		return err
	}
	var selected *instructionsMode
	if err := decodeAskField(mode, "instructions_mode", &selected); err != nil {
		return err
	}
	if limit := min(maxCallerInstructionsBytes, s.contextBudgetBytes()/4); len(text) > limit {
		return fmt.Errorf("instructions may be at most %d bytes on this server", limit)
	}
	if err := validateCallerInstructions(text, selected); err != nil {
		return err
	}
	if strings.TrimSpace(text) != "" {
		req.instructions = text
		req.instructionsMode = instructionsAppend
		if selected != nil {
			req.instructionsMode = *selected
		}
	}
	return nil
}

func (s *Server) decodeAskContext(raw json.RawMessage) (*answerHTTPContext, error) {
	if raw == nil || jsontext.Value(raw).Kind() == jsontext.KindNull {
		return nil, nil
	}
	if !s.cfg.Agent.AskView {
		return nil, errors.New("context is not supported on this server")
	}
	var input responseHTTPContext
	if err := decodeAskField(raw, "context", &input, jsonv2.RejectUnknownMembers(true)); err != nil {
		if syntax, ok := errors.AsType[*jsontext.SyntacticError](err); ok {
			syntax.JSONPointer = "/context" + syntax.JSONPointer
		}
		return nil, err
	}
	if err := rejectJSONNulls(raw, "/context"); err != nil {
		return nil, err
	}
	return input.answerContext(), nil
}

// Decode individual ask fields with the stricter Responses decoder.
func decodeAskField(raw json.RawMessage, field string, dst any, opts ...jsonv2.Options) error {
	if raw == nil {
		return nil
	}
	if jsontext.Value(raw).Kind() == jsontext.KindNull {
		return fmt.Errorf("/%s must not be null", field)
	}
	err := jsonv2.Unmarshal(raw, dst, opts...)
	if semantic, ok := errors.AsType[*jsonv2.SemanticError](err); ok {
		semantic.JSONPointer = jsontext.Pointer("/"+field) + semantic.JSONPointer
	}
	return err
}

// prepareHTTPAsk resolves scope and validates caller context before sending a reply.
// With product IDs, it also supplies the domain binding to the run.
func (s *Server) prepareHTTPAsk(w *askHTTPWriter, ctx context.Context, req *AskRequest, input *answerHTTPContext) (context.Context, []string, error) {
	scope, err := s.resolveRequestScope(ctx, req.Domain)
	if err != nil {
		writeAskError(w, err)
		return ctx, nil, err
	}
	ctx = withScope(ctx, scope)
	if input == nil {
		return ctx, nil, nil
	}

	var stores []string
	if len(input.ProductIDs) != 0 {
		if req.Domain == "" {
			writeError(w, http.StatusBadRequest, "invalid_context", "context product IDs require a domain")
			return ctx, nil, errAskRejected
		}
		stores, err = s.askDomainStores(ctx, req.Domain)
		if err != nil {
			writeAskError(w, err)
			return ctx, nil, err
		}
	}
	req.context, err = input.validate(stores)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_context", err.Error())
		return ctx, nil, err
	}
	obs.AgentAsk(ctx).ContextProducts(req.context.ProductIDs)
	return ctx, stores, nil
}

func normalizeAskQuestion(req AskRequest, caps generationCapabilities) (AskRequest, error) {
	req.Question = strings.TrimSpace(req.Question)
	if req.Question == "" {
		return AskRequest{}, errors.New("question is required")
	}
	if req.Domain != "" && !graph.ValidDomain(req.Domain) {
		return AskRequest{}, errors.New("invalid domain slug")
	}
	return req, req.Generation.validate(caps)
}

// AskHandler serves POST /v1/agent/ask: one question, one bounded
// read-only agent run, and an answer with evidence as JSON or SSE. Mount it behind
// the REST bearer policy (like /mcp). While the agent is disabled the
// endpoint answers 501.
func (s *Server) AskHandler() http.Handler {
	jsonHandler := s.loggedHTTPAsk(obs.AgentRouteAsk, "create", func(w *askHTTPWriter, r *http.Request) error {
		if !s.cfg.Agent.Enabled {
			writeError(w, http.StatusNotImplemented, "agent_disabled", "the ask agent is not enabled on this server")
			return errAskRejected
		}
		req, input, ok := s.decodeAskQuestion(w, r)
		if !ok {
			return errAskRejected
		}

		ctx, cancel := context.WithTimeout(r.Context(), s.timeout)
		defer cancel()
		ctx, stores, err := s.prepareHTTPAsk(w, ctx, &req, input)
		if err != nil {
			return err
		}
		resp, err := s.runAsk(ctx, req, stores, askEvents{})
		if err != nil {
			kind, _ := classifyStreamError(err)
			s.warnAnswerFailure(r.Context(), "agent: ask failed", kind, err)
			writeAskError(w, err)
			return err
		}
		return writeJSON(w, http.StatusOK, resp)
	})
	streamHandler := s.streamHandler(obs.AgentRouteAsk, true)
	reject := s.loggedHTTPAsk(obs.AgentRouteAsk, "create", func(w *askHTTPWriter, _ *http.Request) error {
		writeError(w, http.StatusNotAcceptable, "not_acceptable", "supported response types are application/json and text/event-stream")
		return errAskRejected
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Add("Vary", "Accept")
		w.Header().Set("Cache-Control", "no-store, no-transform")
		switch askRepresentation(r.Header.Values("Accept")) {
		case askJSON:
			jsonHandler.ServeHTTP(w, r)
		case askSSE:
			streamHandler.ServeHTTP(w, r)
		default:
			reject.ServeHTTP(w, r)
		}
	})
}

func writeAskError(w http.ResponseWriter, err error) {
	kind, detail := classifyStreamError(err)
	status := http.StatusBadGateway
	if kind == "agent_timeout" {
		status = http.StatusGatewayTimeout
	}
	writeError(w, status, kind, detail)
}

// StatusHandler serves GET /v1/agent/status: the UI's capability probe
// (enabled, answer, stream, ask_context, and generation capabilities), behind the same bearer policy.
// "stream" reports whether the ask stream endpoint will run the provider
// calls streamed: the agent must be enabled, streaming on, and streaming
// not memoized unsupported for this process.
func (s *Server) StatusHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		unsupported, _ := s.llm.streamState()
		routes, err := s.deprecatedRoutes.status(r.Context())
		body := map[string]any{
			"enabled":           s.cfg.Agent.Enabled,
			"answer":            s.answerEnabled(),
			"generation":        s.generationCapabilities(),
			"stream":            s.cfg.Agent.Enabled && s.cfg.Agent.Stream && !unsupported,
			"deprecated_routes": routes,
			"vocabulary":        s.vocabularyStatus(),
		}
		if s.cfg.Agent.Enabled && s.cfg.Agent.AskView {
			body["ask_context"] = true
		}
		if err != nil {
			body["deprecated_routes_error"] = "unavailable"
		}
		writeJSON(w, http.StatusOK, body)
	})
}

// isTooLarge reports whether err is (or wraps) the body-cap error.
func isTooLarge(err error) bool {
	var mbe *http.MaxBytesError
	if errors.As(err, &mbe) {
		return true
	}
	return strings.Contains(err.Error(), "request body too large")
}

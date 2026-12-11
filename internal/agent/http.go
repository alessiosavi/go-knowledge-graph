package agent

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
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

func (s *Server) loggedHTTPAsk(route string, serve func(http.ResponseWriter, *http.Request) error) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r, log := s.startHTTPAsk(w, r, route)
		log.Finish(r.Context(), serve(w, r))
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
	writeJSON(w, code, errorBody{Error: kind, Detail: detail})
}

// decodeAgentRequest reads the first JSON value for the ask handlers.
func decodeAgentRequest(w http.ResponseWriter, r *http.Request, dst any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, responseBodyCap)
	if err := json.NewDecoder(r.Body).Decode(dst); err != nil {
		writeAgentRequestDecodeError(w, err)
		return false
	}
	return true
}

func writeAgentRequestDecodeError(w http.ResponseWriter, err error) {
	if isTooLarge(err) {
		writeError(w, http.StatusRequestEntityTooLarge, "body_too_large", "request body exceeds the agent limit")
		return
	}
	writeError(w, http.StatusBadRequest, "invalid_json", err.Error())
}

// decodeAskQuestion decodes and validates the ask request body, writing the
// JSON error response itself when the request is unusable.
func (s *Server) decodeAskQuestion(w http.ResponseWriter, r *http.Request) (AskRequest, bool) {
	var req AskRequest
	ok := decodeAgentRequest(w, r, &req)
	obs.AgentAsk(r.Context()).Question(req.Question, req.Domain)
	if !ok {
		return AskRequest{}, false
	}
	req, err := normalizeAskQuestion(req, s.generationCapabilities())
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return AskRequest{}, false
	}
	return req, true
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
	jsonHandler := s.loggedHTTPAsk(obs.AgentRouteAsk, func(w http.ResponseWriter, r *http.Request) error {
		if !s.cfg.Agent.Enabled {
			writeError(w, http.StatusNotImplemented, "agent_disabled", "the ask agent is not enabled on this server")
			return errAskRejected
		}
		req, ok := s.decodeAskQuestion(w, r)
		if !ok {
			return errAskRejected
		}

		ctx, cancel := context.WithTimeout(r.Context(), s.timeout)
		defer cancel()
		scope, err := s.resolveRequestScope(ctx, req.Domain)
		if err != nil {
			writeAskError(w, err)
			return err
		}
		resp, err := s.runWithEvents(withScope(ctx, scope), req, askEvents{})
		if err != nil {
			slog.Warn("agent: ask failed", "err", err)
			writeAskError(w, err)
			return err
		}
		return writeJSON(w, http.StatusOK, resp)
	})
	streamHandler := s.streamHandler(obs.AgentRouteAsk, true)
	reject := s.loggedHTTPAsk(obs.AgentRouteAsk, func(w http.ResponseWriter, _ *http.Request) error {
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
// (enabled, answer, stream, and generation capabilities), behind the same bearer policy.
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

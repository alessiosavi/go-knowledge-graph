package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"time"

	"github.com/alessiosavi/go-knowledge-graph/internal/llmauth"
	"github.com/alessiosavi/go-knowledge-graph/internal/obs"
)

// streamPing is the SSE heartbeat interval; tests override it.
var streamPing = 15 * time.Second

// streamEventsBuf bounds the in-flight event queue between the ask loop and
// the SSE writer.
const streamEventsBuf = 64

// StreamHandler serves the deprecated POST /v1/agent/ask/stream route.
func (s *Server) StreamHandler() http.Handler {
	stream := s.streamHandler(obs.AgentRouteAskStream, false)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer s.deprecatedRoutes.record(deprecatedStreamRoute)
		w.Header().Set("Deprecation", "true")
		w.Header().Add("Link", `</v1/agent/ask>; rel="successor-version"`)
		stream.ServeHTTP(w, r)
	})
}

// streamHandler serves one question and one bounded
// read-only agent run, rendered as Server-Sent Events — `status` after
// preflight, `tool` when a call is about to execute, a single final `delta`
// with the projected answer, `done` with the full AskResponse, and a
// classified `error`. The handler also sends periodic `: ping` heartbeats.
// The ask runs in one goroutine feeding an
// event channel; this handler owns the response writer and serializes
// events and heartbeats through one select loop, stopping on
// request-context cancellation. Mount it behind the REST bearer policy like
// the MCP endpoint; a disabled agent answers 501 before any SSE byte.
func (s *Server) streamHandler(route string, negotiated bool) http.Handler {
	return http.HandlerFunc(func(response http.ResponseWriter, r *http.Request) {
		r, log := s.startHTTPAsk(response, r, route)
		w := &askHTTPWriter{ResponseWriter: response, kind: "create", delivery: "json"}
		askErr := errAskRejected
		finishLog := func(err error) {
			w.finish(r.Context(), log, err)
		}
		finish := finishLog
		defer func() { finish(askErr) }()
		if !s.cfg.Agent.Enabled {
			writeError(w, http.StatusNotImplemented, "agent_disabled", "the ask agent is not enabled on this server")
			return
		}
		req, ok := s.decodeAskQuestion(w, r)
		if !ok {
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), s.timeout)
		defer cancel()
		scope, err := s.resolveRequestScope(ctx, req.Domain)
		if err != nil {
			askErr = err
			if o := evalObservation(ctx); o != nil {
				o.Err = err
			}
			writeAskError(w, err)
			return
		}
		ctx, err = s.llm.prepareStream(withScope(ctx, scope))
		if err != nil {
			askErr = err
			if o := evalObservation(r.Context()); o != nil {
				o.Err = err
			}
			kind, detail := classifyStreamError(err)
			writeError(w, http.StatusBadGateway, kind, detail)
			return
		}

		w.Header().Set("Content-Type", askSSE)
		if !negotiated {
			w.Header().Set("Cache-Control", "no-cache")
		}
		w.Header().Set("X-Accel-Buffering", "no")
		w.WriteHeader(http.StatusOK)
		w.delivery = "sse"
		rc := http.NewResponseController(w)
		flush := func(writeErr error) error {
			if writeErr == nil {
				writeErr = rc.Flush()
			}
			if writeErr != nil {
				return errors.Join(obs.ErrAgentClientWrite, writeErr)
			}
			return nil
		}
		var openingErr error
		if negotiated {
			_, openingErr = io.WriteString(w, ": connected\n\n")
		}
		if askErr = flush(openingErr); askErr != nil {
			return
		}
		writeEvent := func(name string, payload any) error {
			return flush(sseWrite(w, name, payload))
		}
		if askErr = writeEvent("status", map[string]string{"label": "Working"}); askErr != nil {
			return
		}

		type askResult struct {
			resp AskResponse
			err  error
		}
		events := make(chan streamEvent, streamEventsBuf)
		done := make(chan askResult)
		stopped := make(chan error, 1)
		workerDone := make(chan struct{})
		finish = func(err error) {
			cancel()
			stopped <- err
			if evalObservation(ctx) != nil {
				// Wait for observations and ledger settlement in eval.
				<-workerDone
			}
		}
		go func() {
			defer close(workerDone)
			emit := func(ev streamEvent) error {
				select {
				case events <- ev:
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			resp, err := s.runWithEvents(ctx, req, askEvents{tool: emit, stream: true})
			select {
			case done <- askResult{resp: resp, err: err}:
				// The handler owns the terminal log after receiving the result.
			case err := <-stopped:
				finishLog(err)
			}
		}()

		ticker := time.NewTicker(streamPing)
		defer ticker.Stop()
		for {
			select {
			case <-r.Context().Done():
				askErr = r.Context().Err()
				return
			case <-ticker.C:
				_, err := io.WriteString(w, ": ping\n\n")
				if askErr = flush(err); askErr != nil {
					return
				}
			case ev := <-events:
				if askErr = writeEvent("tool", ev); askErr != nil {
					return
				}
			case res := <-done:
				finish = finishLog
				// Drain the events queued before the result so nothing is
				// reordered past the terminal frame.
				for {
					select {
					case ev := <-events:
						if askErr = writeEvent("tool", ev); askErr != nil {
							return
						}
					default:
						if res.err != nil {
							slog.Warn("agent: ask stream failed", "err", res.err)
							kind, detail := classifyStreamError(res.err)
							w.failureClass = kind
							if askErr = writeEvent("error", errorBody{Error: kind, Detail: detail}); askErr == nil {
								askErr = res.err
							}
						} else {
							askErr = writeEvent("delta", map[string]string{"text": res.resp.Answer})
							if askErr == nil {
								askErr = writeEvent("done", res.resp)
							}
							if askErr == nil {
								// A client gone before the terminal frame did not receive it.
								askErr = r.Context().Err()
							}
						}
						return
					}
				}
			}
		}
	})
}

// classifyStreamError maps an ask failure onto the SSE error event,
// mirroring the JSON endpoint's classifications (never the endpoint or key).
func classifyStreamError(err error) (kind, detail string) {
	if class := llmauth.Class(err); class != "" {
		return class, err.Error()
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "agent_timeout", "the agent timed out before answering"
	}
	return "agent_error", err.Error()
}

// sseWrite writes one SSE frame with a JSON payload.
func sseWrite(w io.Writer, event string, payload any) error {
	data, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, data)
	return err
}

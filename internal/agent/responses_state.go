package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"time"

	"github.com/alessiosavi/go-knowledge-graph/internal/config"
	"github.com/alessiosavi/go-knowledge-graph/internal/conversation"
	"github.com/alessiosavi/go-knowledge-graph/internal/graph"
	"github.com/alessiosavi/go-knowledge-graph/internal/obs"
)

type responseConversation struct {
	id, user, requestedUser string
	previousID              string
	access                  conversation.Access
	save                    bool
	parent                  *conversation.Replay
	paged                   bool
	nextReplayPage          conversation.ReplayCursor
	started                 time.Time
	checkpoint              *conversation.Checkpoint
	requested               []string
}

func (s *Server) SetConversationStore(store conversation.ConversationStore) {
	s.conversations = store
}

func responsePrincipal(ctx context.Context) obs.ResponsePrincipal {
	principal := obs.ResponseCaller(ctx)
	if principal.Source == "" {
		return obs.ResponsePrincipal{Name: "direct", Source: obs.ResponseCallerDirect}
	}
	return principal
}

func responseAccess(ctx context.Context, domain string) conversation.Access {
	caller := responsePrincipal(ctx)
	return conversation.Access{
		Principal: conversation.Principal{Name: caller.Name, Source: string(caller.Source)},
		Domain:    domain,
	}
}

func unattestedResponseCaller(r *http.Request) bool {
	return len(r.Header.Values("X-Gkg-Caller")) != 0 &&
		obs.ResponseCaller(r.Context()).Source != obs.ResponseCallerEdgeAttested
}

func rejectUnattestedResponseCaller(w http.ResponseWriter) error {
	const kind = "caller_unattested"
	writeClassifiedError(w, http.StatusForbidden, kind, map[string]string{"error": kind})
	return errAskRejected
}

func (s *Server) prepareResponseConversation(w http.ResponseWriter, ctx context.Context, req responseHTTPRequest, run *responseRunState, started time.Time) error {
	c := &responseConversation{
		user: req.userKey, requestedUser: req.userKey, previousID: req.previousID,
		access: responseAccess(ctx, req.Domain), save: string(req.Store) != "false", started: started,
	}
	if req.previousID == "" {
		c.id = obs.NewConversationID()
		if c.save || c.user != "" {
			if err := ctx.Err(); err != nil {
				return writeConversationError(w, ctx, err)
			}
		}
	} else {
		replay, err := s.conversations.Replay(ctx, c.access, req.previousID)
		if errors.Is(err, conversation.ErrReplayLimit) {
			pageCtx, cancel := c.compactionContext(ctx)
			page, pageErr := s.conversations.ReplayPage(pageCtx, c.access, req.previousID, conversation.ReplayCursor{})
			deadlineReached := compactionDeadlineReached(ctx, pageCtx)
			cancel()
			if deadlineReached {
				return s.writeAnswerRunError(w, ctx, fmt.Errorf("%w: %w", errCompactionFailed, errCompactionTimeBudget))
			}
			if errors.Is(pageErr, conversation.ErrReplayLimit) && page.Head.ConversationID != "" {
				// Authorize the returned scope before reporting an oversized turn.
				pageErr = nil
			}
			replay, err = page.Replay, pageErr
			c.paged, c.nextReplayPage = true, page.Next
		}
		if errors.Is(err, conversation.ErrReplayLimit) {
			return s.writeAnswerRunError(w, ctx, errCompactionFailed)
		}
		if err != nil {
			return writeConversationError(w, ctx, err)
		}
		c.id, c.user, c.parent = replay.Head.ConversationID, replay.Head.User, &replay
	}
	obs.AgentAsk(ctx).Conversation(c.id, req.previousID, responsePrincipal(ctx))
	run.conversation = c
	return nil
}

func (s *Server) writeCreatedResponse(w http.ResponseWriter, ctx context.Context, req responseHTTPRequest, result answerHTTPResult, run responseRunState, includes map[string]bool, started time.Time) error {
	log := obs.AgentAsk(ctx)
	askID := log.ID
	write := func(body any) error {
		logAnswerProjection(log, result.answer, includes["alternatives"])
		return writeJSON(w, http.StatusOK, body)
	}
	c := run.conversation
	if c == nil {
		return write(projectResponse(result.answer, askID, obs.NewConversationID(), started.Unix(),
			result.requested, result.resolved, includes, run))
	}
	if c.checkpoint != nil && responseStatus(result.answer) == "failed" {
		return s.writeAnswerRunError(w, ctx, errors.New("compacted continuation returned no answer"))
	}
	if c.save {
		out := projectResponse(result.answer, askID, c.id, started.Unix(), result.requested, result.resolved, allResponseIncludes, run)
		out.Stored, out.PreviousID = nil, req.previousID
		rendered, err := json.Marshal(out)
		if err != nil {
			return writeConversationError(w, ctx, err)
		}
		projection, err := projectRenderedResponse(rendered, includes)
		if err != nil {
			return writeConversationError(w, ctx, err)
		}
		record := s.responseRecord(req, result, c, rendered, out.OutputText, askID, started)
		if c.parent == nil {
			err = s.conversations.Create(ctx, conversation.Conversation{
				ID: c.id, Access: c.access, User: c.user, CreatedAt: started,
			}, record)
		} else {
			err = s.conversations.Append(ctx, record)
		}
		switch {
		case err == nil:
			return write(projection)
		case !errors.Is(err, conversation.ErrCapacity):
			return writeConversationError(w, ctx, err)
		}
	}
	if c.parent != nil || c.user != "" {
		err := s.conversations.CheckWrite(ctx, conversation.ResponseRecord{
			Access: c.access, User: c.user, ConversationID: c.id, PreviousID: req.previousID, StartedAt: started,
		})
		if err != nil {
			return writeConversationError(w, ctx, err)
		}
	}
	if c.save {
		result.answer.Warnings = append(result.answer.Warnings, "not_stored")
	}
	out := projectResponse(result.answer, askID, c.id, started.Unix(), result.requested, result.resolved, includes, run)
	out.PreviousID = req.previousID
	return write(out)
}

func (s *Server) responseRecord(req responseHTTPRequest, result answerHTTPResult, c *responseConversation, rendered json.RawMessage, output, askID string, started time.Time) conversation.ResponseRecord {
	mode := instructionsAppend
	if req.InstructionsMode != nil {
		mode = *req.InstructionsMode
	}
	digest := sha256.Sum256([]byte(req.Instructions))
	record := conversation.ResponseRecord{
		ID: askID, ConversationID: c.id, PreviousID: req.previousID,
		Access: c.access, User: c.user, StartedAt: started, CreatedAt: started,
		Model: s.llm.model, InstructionsMode: string(mode), InstructionsSHA256: hex.EncodeToString(digest[:]),
		AuthorizationScope: result.scope, Rendered: rendered, Checkpoint: c.checkpoint,
		Turn: conversation.Turn{Input: req.Input, Output: output},
	}
	if s.cfg.Agent.Log == config.AgentLogFull {
		record.Instructions = req.Instructions
	}
	if result.context != nil {
		record.Turn.History = result.context.History
		record.Turn.ContextProductIDs = result.context.ProductIDs
	}
	for _, card := range result.answer.Products {
		record.Turn.Cards = append(record.Turn.Cards, card.ProductID)
	}
	record.Turn.Evidence = result.seen.responseEvidence(record.Turn, result)
	return record
}

func (s *Server) GetResponseHandler() http.Handler {
	return s.responseStateHandler("get", func(w http.ResponseWriter, r *http.Request) error {
		w.Header().Set("Cache-Control", "no-store")
		query, err := url.ParseQuery(r.URL.RawQuery)
		var fields []string
		for field, values := range query {
			switch field {
			case "include", "include[]":
				fields = append(fields, values...)
			default:
				return invalidResponseQuery(w)
			}
		}
		if err != nil {
			return invalidResponseQuery(w)
		}
		includes, err := parseResponseIncludes(fields)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid_include", err.Error())
			return errAskRejected
		}
		ctx := r.Context()
		access, id := responseAccess(ctx, ""), r.PathValue("id")
		record, err := s.conversations.Get(ctx, access, id)
		if err != nil {
			return writeConversationError(w, ctx, err)
		}
		obs.AgentAsk(ctx).Conversation(record.ConversationID, record.PreviousID, responsePrincipal(ctx))
		if err := s.checkStoredResponseScope(w, ctx, record); err != nil {
			return err
		}
		out, err := projectRenderedResponse(record.Rendered, includes)
		if err == nil {
			err = s.conversations.Touch(ctx, access, id)
		}
		if err != nil {
			return writeConversationError(w, ctx, err)
		}
		logStoredResponseProjection(obs.AgentAsk(ctx), record.Rendered, includes["alternatives"])
		return writeJSON(w, http.StatusOK, out)
	})
}

func (s *Server) DeleteResponseHandler() http.Handler {
	return s.responseStateHandler("delete", func(w http.ResponseWriter, r *http.Request) error {
		query, err := url.ParseQuery(r.URL.RawQuery)
		if err != nil {
			return invalidResponseQuery(w)
		}
		ctx := r.Context()
		access := responseAccess(ctx, "")
		if id := r.PathValue("id"); id != "" {
			if len(query) != 0 {
				return invalidResponseQuery(w)
			}
			err = s.conversations.Delete(ctx, access, id)
		} else {
			user := query["user"]
			if len(query) != 1 || len(user) != 1 || !responseUserKey.MatchString(user[0]) {
				return invalidResponseQuery(w)
			}
			err = s.conversations.DeleteUser(ctx, access.Principal, user[0])
		}
		if err != nil {
			return writeConversationError(w, ctx, err)
		}
		w.WriteHeader(http.StatusNoContent)
		return nil
	})
}

func (s *Server) responseStateHandler(kind string, serve func(http.ResponseWriter, *http.Request) error) http.Handler {
	return s.loggedHTTPAsk(obs.AgentRouteResponses, kind, func(w *askHTTPWriter, r *http.Request) error {
		if !s.answerEnabled() {
			writeError(w, http.StatusNotImplemented, "agent_disabled", "structured answers are not enabled on this server")
			return errAskRejected
		}
		if s.conversations == nil {
			writeError(w, http.StatusNotImplemented, "store_unavailable", "conversation storage is disabled")
			return errAskRejected
		}
		if unattestedResponseCaller(r) {
			return rejectUnattestedResponseCaller(w)
		}
		ctx, cancel := context.WithTimeout(r.Context(), s.timeout)
		defer cancel()
		err := serve(w, r.WithContext(ctx))
		if err == nil {
			obs.AgentAsk(ctx).Answer("", "completed")
		}
		return err
	})
}

func invalidResponseQuery(w http.ResponseWriter) error {
	writeError(w, http.StatusBadRequest, "invalid_request", "invalid query parameters")
	return errAskRejected
}

func (s *Server) checkStoredResponseScope(w http.ResponseWriter, ctx context.Context, record conversation.ResponseRecord) error {
	if s.store == nil {
		return writeAnswerReadError(w, ctx, errors.New("graph store is unavailable"))
	}
	domain := record.Access.Domain
	exists, _, err := s.store.DomainStores(ctx, domain)
	if err := writeAnswerReadError(w, ctx, err); err != nil {
		return err
	}
	if !exists {
		return writeConversationError(w, ctx, conversation.ErrNotFound)
	}
	scope, err := s.resolveRequestScope(ctx, domain)
	if err := writeAnswerReadError(w, ctx, err); err != nil {
		return err
	}
	if !responseScopeContains(scope, record.AuthorizationScope) {
		return writeConversationError(w, ctx, conversation.ErrNotFound)
	}
	return nil
}

func responseScopeContains(current graph.Scope, stored []string) bool {
	for _, domain := range stored {
		if !current.Contains(domain) {
			return false
		}
	}
	return true
}

func writeConversationError(w http.ResponseWriter, ctx context.Context, err error) error {
	if timeout := writeAnswerTimeout(w, ctx, err); timeout != nil {
		return timeout
	}
	switch {
	case errors.Is(err, conversation.ErrNotFound):
		writeError(w, http.StatusNotFound, "response_not_found", "response not found")
	case errors.Is(err, conversation.ErrConversationDeleted):
		writeError(w, http.StatusConflict, "conversation_deleted", "conversation was deleted")
	default:
		slog.WarnContext(ctx, "agent: conversation storage failed", "err", err)
		writeError(w, http.StatusBadGateway, "storage_error", "conversation storage operation failed")
	}
	return err
}

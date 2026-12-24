package agent

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/alessiosavi/go-knowledge-graph/internal/conversation"
)

type answerFailure struct {
	status       int
	kind, detail string
	cause        error
}

func (f *answerFailure) Error() string { return f.detail }
func (f *answerFailure) Unwrap() error { return f.cause }

func badAnswerRequest(kind, detail string, cause error) *answerFailure {
	return &answerFailure{http.StatusBadRequest, kind, detail, cause}
}

func classifyAnswerTimeout(ctx context.Context, err error) *answerFailure {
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
	return &answerFailure{http.StatusGatewayTimeout, kind, detail, cause}
}

// errAnswerGraphRead marks graph reads that fail inside the agent run (replay
// rehydration), so they answer like every other graph read on the route.
var errAnswerGraphRead = errors.New("answer graph read failed")

func classifyAnswerReadFailure(ctx context.Context, err error) *answerFailure {
	// A graph read can return an unrelated error after its context expires.
	if timeout := classifyAnswerTimeout(ctx, err); timeout != nil {
		return timeout
	}
	if err == nil {
		return nil
	}
	slog.Warn("agent: answer graph read failed", "err", err)
	return &answerFailure{http.StatusBadGateway, "hydration_error", "could not read graph data for the answer", err}
}

func (s *Server) classifyAnswerRunFailure(ctx context.Context, err error) *answerFailure {
	if timeout := classifyAnswerTimeout(ctx, err); timeout != nil {
		return timeout
	}
	if err == nil {
		return nil
	}
	if errors.Is(err, errCompactionFailed) {
		s.warnAnswerFailure(ctx, "agent: conversation compaction failed", "compaction_failed", err)
		return &answerFailure{http.StatusBadGateway, "compaction_failed", "conversation could not be compacted within the model input budget", err}
	}
	if errors.Is(err, errResponseReplayRead) {
		return classifyConversationFailure(ctx, err)
	}
	if errors.Is(err, errAnswerGraphRead) {
		return classifyAnswerReadFailure(ctx, err)
	}
	kind, detail := classifyStreamError(err)
	s.warnAnswerFailure(ctx, "agent: answer failed", kind, err)
	return &answerFailure{http.StatusBadGateway, kind, detail, err}
}

func classifyConversationFailure(ctx context.Context, err error) *answerFailure {
	if timeout := classifyAnswerTimeout(ctx, err); timeout != nil {
		return timeout
	}
	switch {
	case errors.Is(err, conversation.ErrNotFound):
		return &answerFailure{http.StatusNotFound, "response_not_found", "response not found", err}
	case errors.Is(err, conversation.ErrConversationDeleted):
		return &answerFailure{http.StatusConflict, "conversation_deleted", "conversation was deleted", err}
	default:
		slog.WarnContext(ctx, "agent: conversation storage failed", "err", err)
		return &answerFailure{http.StatusBadGateway, "storage_error", "conversation storage operation failed", err}
	}
}

func staticAuthFailure(err error) bool {
	var provider *providerError
	return errors.As(err, &provider) && (provider.status == http.StatusUnauthorized || provider.status == http.StatusForbidden)
}

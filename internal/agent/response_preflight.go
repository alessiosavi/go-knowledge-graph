package agent

import (
	"context"
	"errors"
	"math"
	"slices"

	"github.com/alessiosavi/go-knowledge-graph/internal/config"
	"github.com/alessiosavi/go-knowledge-graph/internal/obs"
)

const (
	defaultResponseOutputTokens = 8000
	responseContextHeadroom     = 1024
	defaultBytesPerPromptToken  = 4
)

var errResponseTokenBudget = errors.New("agent response input exceeds the token budget")

func (s *Server) responseOutputReserve() int {
	if s.cfg.Agent.MaxTokens != nil {
		return *s.cfg.Agent.MaxTokens
	}
	return defaultResponseOutputTokens
}

func (s *Server) responseInputLimit() int {
	limit := s.cfg.Agent.CompactTokens
	if limit == 0 {
		limit = config.DefaultAgentCompactTokens
	}
	if window := s.cfg.Agent.ContextWindowTokens; window > 0 {
		// Subtract each reservation once. The limit applies to input tokens.
		limit = min(limit, max(0, window-responseContextHeadroom)-s.responseOutputReserve())
	}
	return max(0, limit)
}

func (c *client) promptTokenRatio() float64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.bytesPerPromptToken == 0 {
		return defaultBytesPerPromptToken
	}
	return c.bytesPerPromptToken
}

func (c *client) observePromptTokens(reply chatReply) {
	input, _, ok := reply.usage.Tokens()
	if !ok || input <= 0 || reply.requestBytes == 0 {
		return
	}
	// Bound the influence of anomalous usage reports. One client serves one
	// configured model, and the estimate changes only on measured usage.
	sample := max(0.5, min(16, float64(reply.requestBytes)/float64(input)))
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.bytesPerPromptToken == 0 {
		c.bytesPerPromptToken = defaultBytesPerPromptToken
	}
	c.bytesPerPromptToken += (sample - c.bytesPerPromptToken) / 4
}

func (c *client) estimatePromptTokens(bytes int) float64 {
	return math.Ceil(float64(bytes) / c.promptTokenRatio())
}

func (s *Server) responsePreflight(req chatRequest) error {
	body, err := marshalChatRequest(req)
	if err != nil {
		return err
	}
	if s.llm.estimatePromptTokens(len(body)) > float64(s.responseInputLimit()) {
		return errResponseTokenBudget
	}
	return nil
}

// Check the cheapest possible continuation before executing this model turn's
// tool calls. The actual results are checked before the next provider request.
func (s *Server) preflightResponseToolRound(req chatRequest, assistant chatMessage) error {
	req.Messages = append(req.Messages, assistant)
	for _, call := range assistant.ToolCalls {
		req.Messages = append(req.Messages, chatMessage{Role: "tool", ToolCallID: call.ID, Content: "{}"})
	}
	return s.responsePreflight(req)
}

// Keep the longest prefix of complete tool rounds that fits the final prompt.
func (s *Server) trimResponseFinal(ctx context.Context, req chatRequest, roundStarts []int) chatRequest {
	for _, start := range slices.Backward(roundStarts) {
		if !errors.Is(s.responsePreflight(req), errResponseTokenBudget) {
			break
		}
		obs.AgentAsk(ctx).ReachContextBudget()
		req.Messages = req.Messages[:start]
	}
	return req
}

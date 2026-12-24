package agent

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"

	"github.com/alessiosavi/go-knowledge-graph/internal/config"
	"github.com/alessiosavi/go-knowledge-graph/internal/obs"
)

const (
	defaultResponseOutputTokens = 8000
	responseContextHeadroom     = 1024
	minBytesPerPromptToken      = 3.0
	maxBytesPerPromptToken      = 4.5
	minCalibrationRequestBytes  = 8 << 10
	promptTokenSampleCount      = 16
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
		return minBytesPerPromptToken
	}
	return c.bytesPerPromptToken
}

func (c *client) observePromptTokens(reply chatReply) {
	input, _, ok := reply.usage.Tokens()
	if !ok || input <= 0 || reply.requestBytes < minCalibrationRequestBytes {
		return
	}
	// The client serves one configured model. Keep a rolling median, with
	// at least two measurements before relaxing the conservative default.
	sample := max(minBytesPerPromptToken, min(maxBytesPerPromptToken, float64(reply.requestBytes)/float64(input)))
	c.mu.Lock()
	defer c.mu.Unlock()
	c.promptTokenSamples[c.nextPromptTokenSample] = sample
	c.nextPromptTokenSample = (c.nextPromptTokenSample + 1) % promptTokenSampleCount
	c.promptTokenSamplesUsed = min(c.promptTokenSamplesUsed+1, promptTokenSampleCount)
	if c.promptTokenSamplesUsed >= 2 {
		samples := c.promptTokenSamples
		recent := samples[:c.promptTokenSamplesUsed]
		slices.Sort(recent)
		middle := len(recent) / 2
		c.bytesPerPromptToken = (recent[middle] + recent[(len(recent)-1)/2]) / 2
	}
}

func (c *client) estimatePromptTokens(bytes int) float64 {
	return math.Ceil(float64(bytes) / c.promptTokenRatio())
}

func (s *Server) responseInputBytes() float64 {
	return float64(s.responseInputLimit()) * s.llm.promptTokenRatio()
}

func (s *Server) responsePreflight(req chatRequest) error {
	limit := req.termInputBytes
	if limit == 0 {
		limit = s.responseInputBytes()
	}
	return preflightResponseBytes(req, limit)
}

func preflightResponseBytes(req chatRequest, limit float64) error {
	body, err := marshalChatRequest(req)
	if err != nil {
		return err
	}
	if float64(len(body)) > limit {
		return errResponseTokenBudget
	}
	return nil
}

// buildResponsesRequest chooses the initial request before any answer call.
// Compaction is needed only if the replay crowds out even the final request
// or if the store could only read the replay in pages.
func (s *Server) buildResponsesRequest(ctx context.Context, question string, answer *answerLoopState, callLimit int, req chatRequest) (chatRequest, responsePrompt, error) {
	response := answer.responses
	if s.cfg.Agent.ContextWindowTokens > 0 {
		reserve := s.responseOutputReserve()
		req.MaxTokens = &reserve
	}
	in := responsePromptInput{
		input: question, instructions: response.instructions, mode: response.instructionsMode,
		maxProducts: answer.maxProducts, callLimit: callLimit,
		reference: responsePromptReference{context: answer.conversation},
	}
	c := response.conversation
	if in.instructions == "" && !in.reference.hasConversation() && (c == nil || c.parent == nil) {
		in.input = strings.TrimSpace(in.input)
	}
	prompt := buildResponsePrompts(ctx, s.cfg, in)
	prompt.activateEventRule(ctx, s.hasScreenEvent(ctx, answer))
	if c != nil && c.parent != nil {
		var err error
		prompt, err = s.fitResponseReplay(ctx, answer, req, in, prompt)
		if err != nil {
			return chatRequest{}, responsePrompt{}, err
		}
	}
	if c != nil && c.save {
		answer.Seen.observedProducts = make(map[string]struct{})
		answer.Seen.observedChunks = make(map[string]string)
	}

	req.Messages = prompt.messages
	if err := s.responsePreflight(prompt.withEventRule(req)); err != nil {
		if !errors.Is(err, errResponseTokenBudget) {
			return chatRequest{}, responsePrompt{}, err
		}
		obs.AgentAsk(ctx).ReachContextBudget()
		req.Tools, req.ToolChoice = nil, ""
	}
	return req, prompt, nil
}

func (s *Server) fitResponseReplay(ctx context.Context, answer *answerLoopState, req chatRequest, in responsePromptInput, base responsePrompt) (responsePrompt, error) {
	c := answer.responses.conversation
	if c.paged && len(c.parent.Turns) == 0 {
		return responsePrompt{}, errCompactionFailed
	}
	prompt := base
	if !c.paged {
		if err := s.rehydrateResponse(ctx, answer, c, *c.parent, &in.reference); err != nil {
			return responsePrompt{}, fmt.Errorf("%w: %w", errAnswerGraphRead, err)
		}
		prompt = buildResponsePrompts(ctx, s.cfg, in)
		prompt.eventRule = base.eventRule
		if prompt.eventRule == "" {
			prompt.activateEventRule(ctx, s.hasReplayEvent(ctx, in.reference.products))
		}
	}
	err := errResponseTokenBudget
	if !c.paged {
		err = s.preflightResponseFinal(req, prompt)
	}
	if errors.Is(err, errResponseTokenBudget) {
		if err := s.preflightResponseFinal(req, base); err != nil {
			return responsePrompt{}, err
		}
		if err := s.compactResponseReplay(ctx, answer, &in.reference); err != nil {
			// A usage sample can change the estimate while summarizing.
			// Use intact replay if it now fits and compaction was optional.
			if c.paged || !errors.Is(err, errCompactionFailed) || ctx.Err() != nil || s.preflightResponseFinal(req, prompt) != nil {
				return responsePrompt{}, err
			}
		} else {
			eventRule := prompt.eventRule
			prompt = buildResponsePrompts(ctx, s.cfg, in)
			prompt.eventRule = eventRule
			// A paged replay first has its complete ledger after compaction.
			if c.paged && prompt.eventRule == "" {
				prompt.activateEventRule(ctx, s.hasReplayEvent(ctx, in.reference.products))
			}
			if err := s.preflightResponseFinal(req, prompt); err != nil {
				return responsePrompt{}, fmt.Errorf("%w: %w", errCompactionFailed, err)
			}
		}
	} else if err != nil {
		return responsePrompt{}, err
	}
	answer.responses.replayedTurns = len(in.reference.replayedTurns)
	aliases := make(map[string]bool)
	for _, product := range in.reference.products {
		for _, alias := range product.requestedAliases {
			aliases[alias] = true
		}
	}
	c.requested = slices.DeleteFunc(c.requested, func(id string) bool { return !aliases[id] })
	return prompt, nil
}

func (s *Server) preflightResponseFinal(req chatRequest, prompt responsePrompt) error {
	req.Messages = prompt.messages
	return s.responsePreflight(prompt.finalRequest(req))
}

func (prompt responsePrompt) finalRequest(req chatRequest) chatRequest {
	req.Messages = slices.Clone(req.Messages)
	req.Messages[0].Content = prompt.eventSystem(prompt.finalSystem)
	req.Tools, req.ToolChoice = nil, ""
	return req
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

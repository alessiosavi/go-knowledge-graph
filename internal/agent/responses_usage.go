package agent

import (
	"context"
	"math"

	"github.com/alessiosavi/go-knowledge-graph/internal/obs"
)

type responseRunState struct {
	instructions     string
	instructionsMode instructionsMode
	maxToolCalls     int
	executed         int
	providerCalls    int
	replayedTurns    int
	calls            []EvidenceItem
	usage            *responseUsage
	conversation     *responseConversation
}

func recordResponseProviderCall(ctx context.Context) {
	if answer := answerMode(ctx); answer != nil && answer.responses != nil {
		answer.responses.providerCalls++
	}
}

type responseUsage struct {
	InputTokens  int64 `json:"input_tokens"`
	OutputTokens int64 `json:"output_tokens"`
	TotalTokens  int64 `json:"total_tokens"`
	Steps        int   `json:"steps"`
	ToolCalls    int   `json:"tool_calls"`
	Estimated    bool  `json:"estimated"`
}

type askUsageKey struct{}

func withAskUsage(ctx context.Context, response *responseRunState) (context.Context, *responseUsage) {
	var usage *responseUsage
	if response != nil {
		usage = response.usage
	}
	if usage == nil {
		if !obs.AgentAsk(ctx).Enabled() {
			return ctx, nil
		}
		usage = new(responseUsage)
	}
	return context.WithValue(ctx, askUsageKey{}, usage), usage
}

func recordAskUsage(ctx context.Context, reply chatReply) {
	if usage, _ := ctx.Value(askUsageKey{}).(*responseUsage); usage != nil {
		usage.observe(reply)
	}
}

func (u *responseUsage) log(log *obs.AgentAskLog) {
	log.Usage(int(min(u.InputTokens, math.MaxInt)), int(min(u.OutputTokens, math.MaxInt)),
		int(min(u.TotalTokens, math.MaxInt)), u.Estimated)
}

func (u *responseUsage) observe(reply chatReply) {
	input, output, ok := reply.usage.Tokens()
	if !ok || input > math.MaxInt64-output-u.TotalTokens {
		toolBytes := 0
		for _, call := range reply.ToolCalls {
			toolBytes += len(call.Function.Name) + len(call.Function.Arguments)
		}
		input = int64((reply.requestBytes + 3) / 4)
		output = int64((len(reply.Content) + len(reply.ReasoningContent) + toolBytes + 3) / 4)
		u.Estimated = true
	}
	if input <= math.MaxInt64-output-u.TotalTokens {
		u.InputTokens += input
		u.OutputTokens += output
		u.TotalTokens += input + output
	}
}

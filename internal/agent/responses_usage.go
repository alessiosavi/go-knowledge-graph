package agent

import (
	"context"
	"math"
)

type responseRunState struct {
	instructions     string
	instructionsMode instructionsMode
	maxToolCalls     int
	executed         int
	providerCalls    int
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

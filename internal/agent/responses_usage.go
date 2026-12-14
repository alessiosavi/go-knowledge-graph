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

type askUsage struct {
	summary  *responseUsage
	response *responseUsage
}

func withAskUsage(ctx context.Context, response *responseRunState) (context.Context, *responseUsage) {
	var usage askUsage
	if response != nil {
		usage.response = response.usage
	}
	if obs.AgentAsk(ctx).Enabled() {
		usage.summary = new(responseUsage)
	}
	if usage == (askUsage{}) {
		return ctx, nil
	}
	return context.WithValue(ctx, askUsageKey{}, usage), usage.summary
}

func recordAskUsage(ctx context.Context, reply chatReply, accepted bool) {
	usage, _ := ctx.Value(askUsageKey{}).(askUsage)
	if accepted && usage.response != nil {
		usage.response.observe(reply)
	}
	// Failed attempts contribute measured usage or estimates from decoded SSE
	// frames to the summary. The response counts accepted turns only.
	if usage.summary != nil {
		if _, _, measured := reply.usage.Tokens(); accepted || measured || reply.streamOutputBytes != nil {
			usage.summary.observe(reply)
		}
	}
}

func (u *responseUsage) log(log *obs.AgentAskLog) {
	log.Usage(int(min(u.InputTokens, math.MaxInt)), int(min(u.OutputTokens, math.MaxInt)),
		int(min(u.TotalTokens, math.MaxInt)), u.Estimated)
}

func (u *responseUsage) observe(reply chatReply) {
	input, output, ok := reply.usage.Tokens()
	if !ok || input > math.MaxInt64-output-u.TotalTokens {
		var outputBytes int
		if reply.streamOutputBytes != nil {
			outputBytes = *reply.streamOutputBytes
		} else {
			outputBytes = len(reply.Content) + len(reply.ReasoningContent)
			for _, call := range reply.ToolCalls {
				outputBytes += len(call.Function.Name) + len(call.Function.Arguments)
			}
		}
		input = int64((reply.requestBytes + 3) / 4)
		output = int64((outputBytes + 3) / 4)
		u.Estimated = true
	}
	if input <= math.MaxInt64-output-u.TotalTokens {
		u.InputTokens += input
		u.OutputTokens += output
		u.TotalTokens += input + output
	}
}

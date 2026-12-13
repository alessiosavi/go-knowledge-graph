package agent

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/alessiosavi/go-knowledge-graph/internal/obs"
	"golang.org/x/sync/errgroup"
)

type toolTranscript struct {
	evidence         []EvidenceItem
	bytes            int // Tool results and any reserved caller text.
	limitToolResults bool
	clipped          bool // The budget clipped a result, even if a few bytes remain.
	roundStarts      []int
}

func (s *Server) appendToolRound(ctx context.Context, req *chatRequest, reply chatReply, transcript *toolTranscript, emit func(streamEvent) error, responses bool) error {
	assistant := chatMessage{Role: "assistant", Content: reply.Content, ToolCalls: reply.ToolCalls, ExtraContent: reply.ExtraContent}
	if responses || req.keepToolReasoning() {
		assistant.ReasoningContent = reply.ReasoningContent
	}
	if responses {
		if err := s.preflightResponseToolRound(*req, assistant); err != nil {
			if errors.Is(err, errResponseTokenBudget) {
				obs.AgentAsk(ctx).NextStep(s.maxSteps)
				obs.AgentAsk(ctx).ReachContextBudget()
			}
			return err
		}
		transcript.roundStarts = append(transcript.roundStarts, len(req.Messages))
	}
	req.Messages = append(req.Messages, assistant)
	results, err := s.runToolBatch(ctx, reply.ToolCalls, transcript, emit)
	if err != nil {
		return err
	}
	for i, result := range results {
		req.Messages = append(req.Messages, chatMessage{Role: "tool", ToolCallID: reply.ToolCalls[i].ID, Content: result})
	}
	return nil
}

type toolOutcome struct {
	call       obs.AgentToolCall
	label      string
	result     any
	searchLegs []map[string]int
}

var errToolContextBudget = errors.New("tool-result context budget exhausted; answer from the results already gathered")

// runToolBatch admits calls in request order and publishes their outcomes in
// that order. Parallel admission uses the pre-turn transcript, so at most one
// turn's batch can take the transcript over budget. Each result still has the
// usual size cap. For asks with instructions, results also fit the remaining
// budget. The caller takes the tools-less final path when the budget is reached.
func (s *Server) runToolBatch(ctx context.Context, calls []toolCall, transcript *toolTranscript, emit func(streamEvent) error) ([]string, error) {
	if len(calls) == 0 {
		return nil, nil
	}
	answer := answerMode(ctx)
	var response *responseRunState
	if answer != nil {
		response = answer.responses
	}
	log := obs.AgentAsk(ctx)
	step := log.NextStep(s.maxSteps)
	limit := s.cfg.Agent.ToolCallLimit()
	outcomes := make([]toolOutcome, len(calls))
	admitted := 0
	evidence := evidenceFor(ctx)
	for i, tc := range calls {
		call := &outcomes[i].call
		*call = obs.AgentToolCall{Step: step, Call: i + 1, Tool: tc.Function.Name, Arguments: tc.Function.Arguments}
		switch {
		case answer != nil && !answerToolAllowed(call.Tool):
			call.Err, call.Refused = errAnswerToolUnavailable, obs.RefusedToolNotAllowed
		case s.contextBudgetReached(*transcript):
			call.Err, call.Refused = errToolContextBudget, obs.RefusedContextBudget
		case admitted >= limit:
			call.Err, call.Refused = errors.New("tool-call budget for this step exceeded"), obs.RefusedStepCap
		case response != nil && response.executed+admitted >= response.maxToolCalls:
			call.Err, call.Refused = errors.New("tool-call budget for this response exceeded"), obs.RefusedResponseCap
		default:
			if evidence != nil {
				switch call.Tool {
				case "search":
					evidence.searchPlanned = true
				case "find_products":
					evidence.findPlanned = true
				}
			}
			admitted++
		}
	}

	concurrency := s.cfg.Agent.ToolConcurrency()
	batchSize := len(calls)
	if concurrency == 1 {
		batchSize = 1 // In serial mode each result can stop admission before the next call runs.
	}
	eval := evalObservation(ctx)
	visible := make([]string, len(calls))
	for batch := range slices.Chunk(outcomes, batchSize) {
		var workers errgroup.Group
		workers.SetLimit(concurrency)
		var emitErr error
		var stoppedAt int
		for i := range batch {
			outcome := &batch[i]
			call := &outcome.call
			if concurrency == 1 && s.contextBudgetReached(*transcript) && call.Refused != obs.RefusedToolNotAllowed {
				call.Err, call.Refused = errToolContextBudget, obs.RefusedContextBudget
			}
			if answer == nil {
				outcome.label = toolLabel(call.Tool, call.Arguments, call.Refused != "")
			}
			if emit != nil {
				emitErr = emit(streamEvent{Tool: call.Tool, Label: outcome.label, Arguments: rawOrNull([]byte(call.Arguments)), firstInStep: call.Call == 1})
				if emitErr != nil {
					stoppedAt = call.Call - 1
					batch = batch[:i]
					break
				}
			}
			if call.Refused != "" {
				continue
			}
			workers.Go(func() error {
				// A call that waited for a worker slot must not start once the ask
				// is canceled; it gets the cancellation as its own result.
				if err := ctx.Err(); err != nil {
					call.Err = err
					return nil
				}
				toolCtx := ctx
				var localEval EvalObservation
				if eval != nil {
					toolCtx = WithEvalObservation(toolCtx, &localEval)
				}
				start := time.Now()
				outcome.result, call.Err = s.execTool(toolCtx, call.Tool, json.RawMessage(call.Arguments))
				call.Duration = time.Since(start)
				outcome.searchLegs = localEval.SearchLegs
				return nil // A tool error is an outcome of this call only.
			})
		}
		_ = workers.Wait()

		for i := range batch {
			outcome := &batch[i]
			call := outcome.call
			raw, encErr := json.Marshal(toolPayload(outcome.result, call.Err))
			if encErr != nil {
				raw = json.RawMessage(`{"error":"unencodable tool result"}`)
			}
			call.ResultBytes = len(raw)
			call.Truncated = len(raw) > toolResultCap
			if answer != nil {
				answer.Tools = append(answer.Tools, call.Tool)
				if call.Truncated {
					raw = json.RawMessage(`{"error":"tool result exceeds the answer result budget; narrow the query"}`)
				}
			}
			item := EvidenceItem{Tool: call.Tool, Label: outcome.label, Arguments: rawOrNull([]byte(call.Arguments)), Result: raw}
			if answer == nil {
				transcript.evidence = append(transcript.evidence, item)
			}
			if response != nil && call.Refused == "" {
				response.executed++
				if response.calls != nil {
					response.calls = append(response.calls, item)
				}
			}
			result := transcriptResult(raw)
			if transcript.limitToolResults {
				remaining := s.contextBudgetBytes() - transcript.bytes
				// Leave room for paired replies later in this turn, including refusals.
				pending := len(outcomes) - call.Call
				limit := max(min(remaining, len(emptyToolResult)), remaining-pending*len(emptyToolResult))
				if len(result) > limit {
					result = capTranscriptResult(raw, limit)
					call.Truncated, transcript.clipped = true, true
				}
			}
			if e := evidenceFor(ctx); e != nil {
				v := visibleTool{name: call.Tool}
				if call.Err == nil && encErr == nil && !call.Truncated && result == string(raw) {
					v.result = outcome.result
				}
				e.visible = append(e.visible, v)
				e.clipped = e.clipped || call.Truncated
			} else if answer != nil && !call.Truncated && call.Err == nil && encErr == nil {
				answer.Seen.record(call.Tool, outcome.result)
			}
			outcome.result = nil
			transcript.bytes += len(result)
			visible[call.Call-1] = result
			call.Err, call.Result, call.CapResult = errors.Join(call.Err, encErr), raw, transcriptResult[string]
			log.ToolCall(ctx, call)
			if eval != nil {
				eval.SearchLegs = append(eval.SearchLegs, outcome.searchLegs...)
			}
			s.observeEvalEvidence(ctx, item, result)
			if s.contextBudgetReached(*transcript) {
				log.ReachContextBudget()
			}
		}
		if emitErr != nil {
			for _, pending := range outcomes[stoppedAt:] {
				call := pending.call
				call.Err, call.Refused = emitErr, ""
				log.ToolCall(ctx, call)
			}
			return nil, emitErr
		}
	}
	return visible, nil
}

func toolLabel(tool, arguments string, refused bool) string {
	if refused {
		return "Skipped (limit reached)"
	}
	switch tool {
	case "search":
		var args struct{ Query string }
		if json.Unmarshal([]byte(arguments), &args) == nil {
			if query := strings.TrimSpace(args.Query); query != "" {
				if r := []rune(query); len(r) > 120 {
					query = string(r[:120]) + "…"
				}
				return "Searching the catalogue: " + query
			}
		}
		return "Searching the catalogue"
	case "get_product":
		return "Reading a product"
	case "get_chunks":
		return "Reading passages"
	case "list_documents", "status":
		return "Listing documents"
	case "list_features":
		return "Listing features"
	case "find_products":
		return "Finding products"
	case "get_entity":
		return "Reading an entity"
	case "traverse":
		return "Reading relationships"
	case "cypher":
		return "Querying the graph"
	default:
		return "Calling a tool"
	}
}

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
	opened           []string
	hasEvent         bool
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
	var term *termTurn
	if answer := answerMode(ctx); answer != nil && answer.term != nil && answer.term.openAt != nil {
		term = answer.term
		transcript.opened = make([]string, len(reply.ToolCalls))
	}
	results, err := s.runToolBatch(ctx, reply.ToolCalls, transcript, emit)
	if err != nil {
		return err
	}
	for i, result := range results {
		if term != nil {
			term.recordOpen(transcript.opened[i], len(req.Messages))
		}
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

var errAnswerToolResultBudget = errors.New("tool result exceeds the answer result budget; narrow the query")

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
	var view *askViewRun
	if answer != nil {
		response = answer.responses
		view = answer.view
	}
	log := obs.AgentAsk(ctx)
	step := log.NextStep(s.maxSteps)
	limit := s.cfg.Agent.ToolCallLimit()
	outcomes := make([]toolOutcome, len(calls))
	admitted := 0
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
			admitted++
		}
	}

	concurrency := s.cfg.Agent.ToolConcurrency()
	batchSize := len(calls)
	if concurrency == 1 {
		batchSize = 1 // In serial mode each result can stop admission before the next call runs.
	}
	eval := evalObservation(ctx)
	telemetry := currentAnswerTelemetry(ctx)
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
			if answer == nil || view != nil {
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
			payload := toolPayload(outcome.result, call.Err)
			if view != nil {
				payload = modelToolResult(payload)
			}
			raw, encErr := json.Marshal(payload)
			if encErr != nil {
				raw = json.RawMessage(`{"error":"unencodable tool result"}`)
			}
			limit := toolResultCap
			if transcript.limitToolResults {
				remaining := s.contextBudgetBytes() - transcript.bytes
				// Leave room for paired replies later in this turn, including refusals.
				pending := len(outcomes) - call.Call
				limit = min(limit, max(min(remaining, len(emptyToolResult)), remaining-pending*len(emptyToolResult)))
			}
			if searchResult, ok := payload.(searchOut); ok && encErr == nil && len(raw) > limit {
				if dropSearchReferences(searchResult.Hits, len(raw)-limit) > 0 {
					outcome.result = searchResult
					raw, _ = json.Marshal(searchResult) // Only reference counts changed after encoding.
				}
			}
			call.ResultBytes = len(raw)
			call.Truncated = len(raw) > toolResultCap
			replaced := answer != nil && call.Truncated
			if answer != nil {
				answer.Tools = append(answer.Tools, call.Tool)
				if call.Truncated {
					raw, _ = json.Marshal(toolPayload(nil, errAnswerToolResultBudget))
				} else if call.Err == nil && encErr == nil {
					transcript.hasEvent = transcript.hasEvent || toolResultHasEvent(payload)
					answer.Seen.record(call.Tool, outcome.result)
					if record, ok := outcome.result.(productDetailOut); ok && transcript.opened != nil {
						transcript.opened[call.Call-1] = record.ProductID
					}
				}
			}
			item := EvidenceItem{Tool: call.Tool, Label: outcome.label, Arguments: rawOrNull([]byte(call.Arguments)), Result: raw}
			if answer == nil {
				transcript.evidence = append(transcript.evidence, item)
			}
			if view != nil {
				var display any
				if !call.Truncated && call.Err == nil && encErr == nil {
					display = outcome.result
				}
				view.record(item, display)
			}
			if response != nil && call.Refused == "" {
				response.executed++
				if response.calls != nil {
					response.calls = append(response.calls, item)
				}
			}
			result := transcriptResult(raw)
			if len(result) > limit {
				result = capTranscriptResult(raw, limit)
				call.Truncated, transcript.clipped = true, true
			}
			if answer != nil && answer.openedRound == 0 && call.Err == nil && encErr == nil && !call.Truncated {
				if record, ok := outcome.result.(productDetailOut); ok && record.ProductID != "" {
					answer.openedRound = len(transcript.roundStarts)
				}
			}
			transcript.bytes += len(result)
			visible[call.Call-1] = result
			call.Err, call.Result, call.CapResult = errors.Join(call.Err, encErr), raw, transcriptResult[string]
			log.ToolCall(ctx, call)
			if telemetry != nil {
				counted := call
				if replaced {
					counted.Err = errAnswerToolResultBudget
				}
				telemetry.recordTool(counted, s.toolRunner(call.Tool) != nil, answer != nil, outcome.result, result)
			}
			outcome.result = nil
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

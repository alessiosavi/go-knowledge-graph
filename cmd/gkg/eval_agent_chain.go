package main

import (
	"context"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"slices"

	"github.com/alessiosavi/go-knowledge-graph/internal/agent"
	"github.com/alessiosavi/go-knowledge-graph/internal/evalgate"
	"github.com/alessiosavi/go-knowledge-graph/internal/llmusage"
)

const evalAgentPriorTurnFailed = "prior_turn_failed"

type evalAgentTurn struct {
	Turn          int                     `json:"turn"`
	Input         string                  `json:"input"`
	HistoryWindow []evalAgentHistoryEntry `json:"history_window"`
	Status        string                  `json:"status"`
	Reason        string                  `json:"reason,omitempty"`
}

type evalAgentSavedAnswer struct {
	turn       *evalAgentTurn
	outputText *string
}

type evalAgentChainProgress struct {
	next    int
	history []agent.HistoryTurn
	failed  bool
}

func (c *evalAgentChainProgress) remember(profile, user, assistant string) {
	c.history = append(c.history, agent.HistoryTurn{Role: "user", Text: user})
	if profile != evalHistoryWebUI || assistant != "" {
		c.history = append(c.history, agent.HistoryTurn{Role: "assistant", Text: assistant})
	}
	// Web UI truncates on append. Commerce can look farther back for a
	// user entry, but this runner appends a user entry with every reply.
	c.history = c.history[max(0, len(c.history)-evalHistoryEntries):]
}

// Base fields are shared across turns. Caller history and a stored response ID
// would introduce inputs outside this invocation.
func evalAgentChainPayload(payload []byte) ([]byte, error) {
	var wire map[string]json.RawMessage
	if err := jsonv2.Unmarshal(payload, &wire); err != nil {
		return nil, err
	}
	for _, field := range []string{"input", "question", "previous_response_id"} {
		if _, exists := wire[field]; exists {
			return nil, fmt.Errorf("turns cannot be combined with %s", field)
		}
	}
	if raw, exists := wire["context"]; exists {
		var ctx map[string]json.RawMessage
		if err := json.Unmarshal(raw, &ctx); err != nil || ctx == nil {
			return nil, errors.New("chain context must be an object")
		}
		if _, exists := ctx["history"]; exists {
			return nil, errors.New("turns cannot be combined with context.history")
		}
	}
	delete(wire, "turns")
	wire["store"] = json.RawMessage("false")
	wire["include"] = json.RawMessage(`["all"]`)
	return json.Marshal(wire)
}

func evalAgentTurnPayload(base []byte, input string, history []agent.HistoryTurn) ([]byte, error) {
	var wire map[string]json.RawMessage
	if err := json.Unmarshal(base, &wire); err != nil {
		return nil, err
	}
	wire["input"], _ = json.Marshal(input)
	if len(history) > 0 {
		ctx := make(map[string]json.RawMessage)
		if raw := wire["context"]; raw != nil {
			if err := json.Unmarshal(raw, &ctx); err != nil {
				return nil, err
			}
		}
		ctx["history"], _ = json.Marshal(history)
		wire["context"], _ = json.Marshal(ctx)
	}
	return json.Marshal(wire)
}

func evalAgentResponseText(raw json.RawMessage) (*string, error) {
	var response struct {
		OutputText *string `json:"output_text"`
	}
	err := json.Unmarshal(raw, &response)
	return response.OutputText, err
}

// Resume from a durable prefix. A saved success supplies the cleaned text
// from that turn; a saved failure supplies only the terminal chain state.
func resumeEvalAgentChain(q evalAgentQuestion, done map[string]evalAgentSavedAnswer, profile string) (evalAgentChainProgress, error) {
	var progress evalAgentChainProgress
	for i, input := range q.turns {
		id := evalgate.TurnID(q.id, i+1)
		saved, ok := done[id]
		if !ok {
			continue
		}
		turn := saved.turn
		if i != progress.next || turn == nil || turn.Turn != i+1 || turn.Input != input {
			return progress, fmt.Errorf("saved turn %q does not match the frozen chain prefix", id)
		}
		if progress.failed {
			if turn.Status != "failed" || turn.Reason != evalAgentPriorTurnFailed || len(turn.HistoryWindow) != 0 {
				return progress, fmt.Errorf("saved turn %q follows a failed turn", id)
			}
		} else {
			_, evidence, err := evalAgentHistoryWindow(profile, progress.history)
			if err != nil || !slices.Equal(evidence, turn.HistoryWindow) || turn.Reason == evalAgentPriorTurnFailed {
				return progress, fmt.Errorf("saved turn %q does not match its history window", id)
			}
			switch turn.Status {
			case "completed":
				if saved.outputText == nil || turn.Reason != "" {
					return progress, fmt.Errorf("saved turn %q has no completed reply", id)
				}
				progress.remember(profile, input, *saved.outputText)
			case "failed":
				if turn.Reason == "" {
					return progress, fmt.Errorf("saved turn %q has no failure reason", id)
				}
				progress.failed = true
			default:
				return progress, fmt.Errorf("saved turn %q has an invalid status", id)
			}
		}
		progress.next++
	}
	return progress, nil
}

func runEvalAgentChain(ctx context.Context, handler http.Handler, transport *llmusage.Transport, q evalAgentQuestion,
	metadata evalAgentMetadata, profile string, check func() error, appendRow func(evalAgentStructuredAnswer) error) error {
	progress := q.progress
	var stop error
	for i := progress.next; i < len(q.turns); i++ {
		input := q.turns[i]
		metadata.ID = evalgate.TurnID(q.id, i+1)
		turn := &evalAgentTurn{Turn: i + 1, Input: input, HistoryWindow: []evalAgentHistoryEntry{}}
		if progress.failed {
			turn.Status, turn.Reason = "failed", evalAgentPriorTurnFailed
			row := evalAgentStructuredAnswer{evalAgentMetadata: metadata, Route: evalResponsesRoute,
				ErrorClass: turn.Reason, VisibleEvidence: []agent.EvalEvidence{}, SearchLegs: []map[string]int{},
				evalAgentTurn: turn}
			if err := appendRow(row); err != nil {
				return err
			}
			continue
		}
		if err := check(); err != nil {
			return err
		}
		history, evidence, err := evalAgentHistoryWindow(profile, progress.history)
		if err != nil {
			return fmt.Errorf("turn %q: %w", metadata.ID, err)
		}
		payload, err := evalAgentTurnPayload(q.answer, input, history)
		if err != nil {
			return fmt.Errorf("turn %q: %w", metadata.ID, err)
		}
		request := evalAgentQuestion{id: metadata.ID, answer: payload}
		row, answerErr := evalAgentAnswerRow(ctx, handler, transport, request, metadata)
		if row.HTTPStatus >= http.StatusBadRequest && row.ErrorClass == "decode" {
			// A non-JSON HTTP error still supplies a failure status for this turn.
			row.ErrorClass, answerErr = "http", nil
			if row.HTTPStatus == http.StatusGatewayTimeout {
				row.ErrorClass = "timeout"
			}
		}
		turn.HistoryWindow = evidence
		turn.Status = "completed"
		if row.ErrorClass == "" {
			if row.HTTPStatus != http.StatusOK {
				row.ErrorClass = "http"
			} else if output, err := evalAgentResponseText(row.Response); err != nil || output == nil {
				row.ErrorClass = "decode"
			} else {
				progress.remember(profile, input, *output)
			}
		}
		if row.ErrorClass != "" {
			progress.failed = true
			turn.Status, turn.Reason = "failed", row.ErrorClass
		}
		row.evalAgentTurn = turn
		if err := appendRow(row); err != nil {
			return err
		}
		stop = check()
		if stop == nil {
			stop = answerErr
		}
		if stop != nil && !progress.failed {
			return stop
		}
	}
	return stop
}

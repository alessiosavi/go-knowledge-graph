package main

import (
	"context"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"net/http"

	"github.com/alessiosavi/go-knowledge-graph/internal/agent"
	"github.com/alessiosavi/go-knowledge-graph/internal/evalgate"
	"github.com/alessiosavi/go-knowledge-graph/internal/llmusage"
)

type evalAgentChainProgress struct {
	evalgate.ChainReplay
	next int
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

// Resume from a durable prefix, verifying the same evidence the scorer uses.
func resumeEvalAgentChain(q evalAgentQuestion, done map[string]*evalgate.ChainRecord, profile string) (evalAgentChainProgress, error) {
	var progress evalAgentChainProgress
	for i, input := range q.turns {
		id := evalgate.TurnID(q.id, i+1)
		saved, ok := done[id]
		if !ok {
			continue
		}
		if i != progress.next || saved == nil {
			return progress, fmt.Errorf("saved turn %q does not match the frozen chain prefix", id)
		}
		if _, err := progress.VerifyTurn(profile, i+1, input, *saved); err != nil {
			return progress, fmt.Errorf("saved turn %q: %w", id, err)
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
		if err := ctx.Err(); err != nil {
			return err
		}
		input := q.turns[i]
		metadata.ID = evalgate.TurnID(q.id, i+1)
		turn := &evalgate.ChainTurn{Turn: i + 1, Input: input, HistoryProfile: profile,
			HistoryWindow: []evalgate.HistoryEvidence{}}
		if progress.Failed {
			turn.Status, turn.Reason = "failed", evalgate.PriorTurnFailed
			row := evalAgentStructuredAnswer{evalAgentMetadata: metadata, Route: evalResponsesRoute,
				ErrorClass: turn.Reason, VisibleEvidence: []agent.EvalEvidence{}, SearchLegs: []map[string]int{},
				ChainTurn: turn}
			if err := appendRow(row); err != nil {
				return err
			}
			continue
		}
		if err := check(); err != nil {
			return err
		}
		history, evidence, err := progress.Window(profile)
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
		reply := evalgate.ChainRecord{HTTPStatus: row.HTTPStatus, ErrorClass: row.ErrorClass, Response: row.Response}
		status, text := reply.ReplayOutcome(profile)
		if status == "failed" {
			if row.ErrorClass == "" {
				row.ErrorClass = "decode"
				if row.HTTPStatus != http.StatusOK {
					row.ErrorClass = "http"
				}
			}
			progress.Failed = true
		} else {
			progress.Remember(profile, input, text)
		}
		turn.Status, turn.Reason = status, row.ErrorClass
		row.ChainTurn = turn
		// An invocation interruption leaves the active turn pending. A
		// handler timeout with a live invocation is a recorded failure.
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := appendRow(row); err != nil {
			return err
		}
		stop = check()
		if stop == nil {
			stop = answerErr
		}
		if stop != nil && !progress.Failed {
			return stop
		}
	}
	return stop
}

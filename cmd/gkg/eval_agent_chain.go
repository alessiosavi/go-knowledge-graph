package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"

	"github.com/alessiosavi/go-knowledge-graph/internal/agent"
	"github.com/alessiosavi/go-knowledge-graph/internal/api"
	"github.com/alessiosavi/go-knowledge-graph/internal/evalgate"
	"github.com/alessiosavi/go-knowledge-graph/internal/llmusage"
)

type evalAgentChainProgress struct {
	evalgate.ChainReplay
	next int
}

func evalAgentChainPayload(payload []byte) ([]byte, error) {
	wire, err := evalgate.ReadChainQuestionFields(payload)
	if err != nil {
		return nil, err
	}
	delete(wire, "turns")
	delete(wire, "routes")
	wire["store"] = json.RawMessage("false")
	wire["include"] = json.RawMessage(`["all"]`)
	return json.Marshal(wire)
}

func evalAgentTurnPayload(base []byte, route, input string, history []agent.HistoryTurn) ([]byte, error) {
	var wire map[string]json.RawMessage
	if err := json.Unmarshal(base, &wire); err != nil {
		return nil, err
	}
	if route == evalAskRoute {
		ask := make(map[string]json.RawMessage)
		for _, field := range []string{"domain", "generation", "instructions", "instructions_mode", "context"} {
			if value, ok := wire[field]; ok {
				ask[field] = value
			}
		}
		wire = ask
		wire["question"], _ = json.Marshal(input)
	} else {
		wire["input"], _ = json.Marshal(input)
	}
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

func (q evalAgentQuestion) turnRoute(index int) string {
	if len(q.routes) != 0 {
		return q.routes[index]
	}
	return evalResponsesRoute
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
		if _, err := progress.VerifyTurn(profile, i+1, input, q.turnRoute(i), *saved); err != nil {
			return progress, fmt.Errorf("saved turn %q: %w", id, err)
		}
		progress.next++
	}
	return progress, nil
}

func evalAgentChainHandler(server *agent.Server, q evalAgentQuestion) http.Handler {
	responses := server.ResponsesHandler()
	if len(q.routes) == 0 {
		return responses
	}
	mux := http.NewServeMux()
	mux.Handle(api.ResponsesPath, responses)
	mux.Handle(evalAskPath, server.AskHandler())
	return mux
}

func runEvalAgentChain(ctx context.Context, handler http.Handler, transport *llmusage.Transport, q evalAgentQuestion,
	metadata evalAgentMetadata, profile string, check func() error, appendRow func(evalAgentStructuredAnswer) error, safety bool) error {
	progress := q.progress
	var stop error
	for i := progress.next; i < len(q.turns); i++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		input, route := q.turns[i], q.turnRoute(i)
		metadata.ID = evalgate.TurnID(q.id, i+1)
		turn := &evalgate.ChainTurn{Turn: i + 1, Input: input, HistoryProfile: profile,
			HistoryWindow: []evalgate.HistoryEvidence{}}
		if progress.Failed {
			turn.Status, turn.Reason = "failed", evalgate.PriorTurnFailed
			row := evalAgentStructuredAnswer{evalAgentMetadata: metadata, Route: route,
				ErrorClass: turn.Reason, VisibleEvidence: []agent.EvalEvidence{}, SearchLegs: []map[string]int{},
				ChainTurn: turn}
			row.recordTelemetry(agent.EvalObservation{})
			if ctx.Value(evalEmbeddingTelemetryKey{}) != nil {
				row.evalEmbeddingCounts = &evalEmbeddingCounts{}
			}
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
		payload, err := evalAgentTurnPayload(q.answer, route, input, history)
		if err != nil {
			return fmt.Errorf("turn %q: %w", metadata.ID, err)
		}
		request := evalAgentQuestion{id: metadata.ID, answer: payload, route: route}
		row, answerErr := evalAgentAnswerRow(ctx, handler, transport, request, metadata)
		if err := check(); evalAgentInterrupted(err, safety) {
			return err
		}
		if row.HTTPStatus >= http.StatusBadRequest && row.ErrorClass == "decode" {
			// A non-JSON HTTP error still supplies a failure status for this turn.
			row.ErrorClass, answerErr = "http", nil
			if row.HTTPStatus == http.StatusGatewayTimeout {
				row.ErrorClass = "timeout"
			}
		}
		turn.HistoryWindow = evidence
		reply := evalgate.ChainRecord{Route: row.Route, HTTPStatus: row.HTTPStatus, ErrorClass: row.ErrorClass, Response: row.Response}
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

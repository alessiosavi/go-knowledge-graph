package evalgate

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"slices"

	"github.com/alessiosavi/go-knowledge-graph/internal/conversation"
)

const PriorTurnFailed = "prior_turn_failed"

type ChainTurn struct {
	Turn           int               `json:"turn"`
	Input          string            `json:"input"`
	HistoryWindow  []HistoryEvidence `json:"history_window"`
	HistoryProfile string            `json:"history_profile"`
	Status         string            `json:"status"`
	Reason         string            `json:"reason,omitempty"`
}

// ChainRecord is the evidence used both to resume an invocation and to score it.
type ChainRecord struct {
	ChainTurn
	RunID      string          `json:"run_id"`
	Route      string          `json:"route"`
	HTTPStatus int             `json:"http_status"`
	ErrorClass string          `json:"error_class"`
	Response   json.RawMessage `json:"response"`
}

func (r ChainRecord) reply() (status, text string) {
	if r.HTTPStatus != http.StatusOK {
		return "", ""
	}
	if r.Route == AskRoute {
		if text, ok := decodeAskReply(r.Response); ok && r.ErrorClass == "" {
			return "completed", text
		}
		return "", ""
	}
	var body struct {
		Contract   string  `json:"contract"`
		Status     string  `json:"status"`
		OutputText *string `json:"output_text"`
	}
	if json.Unmarshal(r.Response, &body) != nil ||
		body.Contract != responseContract || body.OutputText == nil {
		return "", ""
	}
	return body.Status, *body.OutputText
}

// ReplayOutcome follows the two original clients' handling of incomplete replies.
func (r ChainRecord) ReplayOutcome(profile string) (status, text string) {
	status, text = r.reply()
	switch {
	case status == "completed" && r.ErrorClass == "":
		return status, text
	case status == "incomplete" && profile == HistoryWebUI && text != "":
		return status, text
	default:
		return "failed", ""
	}
}

// VerifyTurn validates and consumes one saved turn. Its return value is the
// exact window sent for that turn, reconstructed from earlier accepted replies.
func (c *ChainReplay) VerifyTurn(profile string, ordinal int, input, route string, r ChainRecord) ([]conversation.HistoryTurn, error) {
	if r.Turn != ordinal || r.Input != input || r.Route != route ||
		r.HistoryProfile != profile || r.HistoryWindow == nil {
		return nil, errors.New("turn metadata differs from the frozen chain or invocation")
	}
	if c.Failed {
		if r.Status != "failed" || r.Reason != PriorTurnFailed || r.ErrorClass != PriorTurnFailed ||
			len(r.HistoryWindow) != 0 || r.HTTPStatus != 0 ||
			(len(r.Response) != 0 && !bytes.Equal(bytes.TrimSpace(r.Response), []byte("null"))) {
			return nil, errors.New("turn after a failed turn must be skipped")
		}
		return nil, nil
	}

	window, evidence, err := c.Window(profile)
	if err != nil {
		return nil, err
	}
	if !slices.Equal(evidence, r.HistoryWindow) {
		return nil, errors.New("recorded history window differs from replay")
	}

	status, text := r.ReplayOutcome(profile)
	if r.Status != status || r.Reason != r.ErrorClass || r.Reason == PriorTurnFailed {
		return nil, errors.New("turn status or reason differs from its response")
	}
	if status == "failed" {
		replyStatus, _ := r.reply()
		if r.Reason == "" || replyStatus == "completed" || r.HTTPStatus == 0 {
			return nil, errors.New("failed turn lacks failure evidence or contains a completed response")
		}
		c.Failed = true
	} else {
		if status == "incomplete" && r.Reason == "" {
			return nil, errors.New("incomplete turn lacks an outcome reason")
		}
		c.Remember(profile, r.Input, text)
	}
	return window, nil
}

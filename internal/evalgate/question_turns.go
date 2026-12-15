package evalgate

import (
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// ReadQuestionTurns recognizes only the exact turns key in a frozen row.
func ReadQuestionTurns(raw []byte) ([]string, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, err
	}
	value, exists := fields["turns"]
	if !exists {
		return nil, nil
	}
	var turns []string
	if err := json.Unmarshal(value, &turns); err != nil || len(turns) == 0 {
		return nil, errors.New("turns must be a nonempty array of user texts")
	}
	for _, text := range turns {
		if strings.TrimSpace(text) == "" {
			return nil, errors.New("turns must contain nonblank user texts")
		}
	}
	return turns, nil
}

// ReadChainQuestionFields decodes the base fields shared by a chain's turns.
// Caller input, history, and stored response IDs would bypass chain replay.
func ReadChainQuestionFields(raw []byte) (map[string]json.RawMessage, error) {
	var fields map[string]json.RawMessage
	if err := jsonv2.Unmarshal(raw, &fields); err != nil {
		return nil, err
	}
	for _, field := range []string{"input", "question", "previous_response_id"} {
		if _, exists := fields[field]; exists {
			return nil, fmt.Errorf("turns cannot be combined with %s", field)
		}
	}
	if rawContext, exists := fields["context"]; exists {
		var ctx map[string]json.RawMessage
		if err := json.Unmarshal(rawContext, &ctx); err != nil || ctx == nil {
			return nil, errors.New("chain context must be an object")
		}
		if _, exists := ctx["history"]; exists {
			return nil, errors.New("turns cannot be combined with context.history")
		}
	}
	return fields, nil
}

// TurnID identifies one 1-based turn in both output and frozen scoring rows.
func TurnID(id string, turn int) string {
	return id + "#t" + strconv.Itoa(turn)
}

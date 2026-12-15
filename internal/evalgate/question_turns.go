package evalgate

import (
	"encoding/json"
	"errors"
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

// TurnID identifies one 1-based turn in both output and frozen scoring rows.
func TurnID(id string, turn int) string {
	return id + "#t" + strconv.Itoa(turn)
}

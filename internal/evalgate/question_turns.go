package evalgate

import (
	"encoding/json"
	"errors"
	"strconv"
	"strings"
)

// QuestionTurns is optional in a frozen question. When present it must contain
// at least one user text.
type QuestionTurns []string

func (t *QuestionTurns) UnmarshalJSON(raw []byte) error {
	var turns []string
	if err := json.Unmarshal(raw, &turns); err != nil || len(turns) == 0 {
		return errors.New("turns must be a nonempty array of user texts")
	}
	for _, text := range turns {
		if strings.TrimSpace(text) == "" {
			return errors.New("turns must contain nonblank user texts")
		}
	}
	*t = turns
	return nil
}

// TurnID identifies one 1-based turn in both output and frozen scoring rows.
func TurnID(id string, turn int) string {
	return id + "#t" + strconv.Itoa(turn)
}

package vocabulary

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// Turn is a received conversation turn, ordered oldest to newest in history.
type Turn struct{ Role, Text string }

type Outcome string

const (
	None     Outcome = "none"
	Ask      Outcome = "ask"
	Resolved Outcome = "resolved"
)

// Decision records how the current request applies the active vocabulary.
// Term and Reading reference the active snapshot and are read-only to callers.
type Decision struct {
	Outcome    Outcome
	Term       *Term
	Reading    *Reading
	PickSource string
	OtherType  bool
	Phrase     string
	Reason     string
}

// Match derives term state from the current request and the received user turns.
func (a Active) Match(current string, history []Turn) Decision {
	applied := Decision{Outcome: None, PickSource: "none", Reason: "unapplied"}
	if len(a.Terms) == 0 {
		return applied
	}
	users := make([]string, 0, len(history))
	for _, turn := range history {
		if turn.Role == "user" {
			users = append(users, Fold(turn.Text))
		}
	}
	current = Fold(current)
	for i := range a.Terms {
		candidate := a.Terms[i].match(current, users)
		if candidate.Term == nil {
			continue
		}
		if applied.Term != nil {
			return Decision{Outcome: None, PickSource: "none", Reason: "multi_term"}
		}
		applied = candidate
	}
	return applied
}

func (t *Term) match(current string, users []string) Decision {
	phrase := matchPhrase(current, t.Phrases, false)
	currentMention := phrase != ""
	firstMention := len(users)
	for i, user := range users {
		if mention := matchPhrase(user, t.Phrases, false); mention != "" {
			firstMention = i
			if !currentMention {
				phrase = mention
			}
			break
		}
	}
	if phrase == "" {
		return Decision{}
	}

	pick, pickCount := t.matchReadings(current, false)
	other, otherCount := t.matchReadings(current, true)
	if !currentMention && pickCount == 0 && otherCount == 0 {
		return Decision{}
	}
	decision := Decision{Outcome: Ask, Term: t, PickSource: "none", OtherType: otherCount > 0, Phrase: phrase}
	switch pickCount {
	case 1:
		decision.Outcome, decision.Reading, decision.PickSource = Resolved, pick, "current"
		return decision
	case 0:
		// Only received user turns strictly after the first mention can supply a prior pick.
		for i := len(users) - 1; i > firstMention; i-- {
			if prior, count := t.matchReadings(users[i], false); count == 1 {
				decision.Outcome, decision.Reading, decision.PickSource = Resolved, prior, "history"
				return decision
			}
		}
		if len(t.Readings) == 1 {
			decision.Outcome, decision.Reading, decision.PickSource = Resolved, &t.Readings[0], "single"
		} else if otherCount == 1 {
			decision.Outcome, decision.Reading, decision.PickSource = Resolved, other, "other_type"
		}
	}
	return decision
}

func (t *Term) matchReadings(text string, otherType bool) (*Reading, int) {
	var match *Reading
	count := 0
	for i := range t.Readings {
		reading := &t.Readings[i]
		phrases := reading.PickPhrases
		if otherType {
			phrases = reading.OtherTypePhrases
		}
		if matchPhrase(text, phrases, true) != "" {
			match = reading
			count++
		}
	}
	return match, count
}

// matchPhrase returns the configured spelling. A prefix match may end inside a word.
func matchPhrase(text string, phrases []string, prefix bool) string {
	for _, phrase := range phrases {
		folded := Fold(phrase)
		for offset := 0; folded != "" && offset < len(text); {
			index := strings.Index(text[offset:], folded)
			if index < 0 {
				break
			}
			start := offset + index
			left, _ := utf8.DecodeLastRuneInString(text[:start])
			right, _ := utf8.DecodeRuneInString(text[start+len(folded):])
			if !isWordRune(left) && (prefix || !isWordRune(right)) {
				return phrase
			}
			offset = start + 1
		}
	}
	return ""
}

func isWordRune(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsNumber(r) || unicode.IsMark(r) || r == '_'
}

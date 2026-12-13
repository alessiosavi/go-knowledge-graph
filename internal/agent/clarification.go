package agent

import (
	"regexp"
	"slices"
	"strings"
)

const (
	clarifyEN = "Which item or context do you mean?"
	clarifyIT = "A quale strumento o contesto ti riferisci?"
)

// A product filter is a predicate to prove, never a product identifier.
// Keep the original question for first-turn retrieval. Only a short reply to
// our outstanding clarification can narrow it without a selected product.
type evidenceConstraint struct {
	expression, qualifier []string
	product, italian      bool
}

var productRequest = regexp.MustCompile(`(?i)^(?:(?:show me |find )?(products?) with|(?:mostrami |cerca )?(prodott[io]) con)\s+(.+)$`)

func requestedConstraint(question string) evidenceConstraint {
	m := productRequest.FindStringSubmatch(strings.TrimSpace(question))
	if m == nil {
		return evidenceConstraint{}
	}
	words := terms(m[3])
	if len(words) == 0 {
		return evidenceConstraint{}
	}
	return evidenceConstraint{expression: words, product: true, italian: m[2] != ""}
}

func resolveConstraint(question string, words []string, answer *answerLoopState) evidenceConstraint {
	current := requestedConstraint(question)
	if current.product || answer == nil || len(words) == 0 || len(words) > 4 || strings.ContainsAny(question, "?!\n") {
		return current
	}
	var input, output string
	if c := answer.conversation; c != nil && (len(c.History) > 0 || len(c.ProductIDs) > 0) {
		n := len(c.History)
		if len(c.ProductIDs) > 0 || n < 2 || c.History[n-2].Role != "user" || c.History[n-1].Role != "assistant" {
			return current
		}
		input, output = c.History[n-2].Text, c.History[n-1].Text
	} else if r := answer.responses; r != nil && r.conversation != nil && r.conversation.parent != nil {
		turns := r.conversation.parent.Turns
		if len(turns) == 0 {
			return current
		}
		last := turns[len(turns)-1]
		input, output = last.Input, last.Output
	}
	output = strings.TrimSpace(output)
	it := strings.HasSuffix(output, clarifyIT)
	if !it && !strings.HasSuffix(output, clarifyEN) {
		return current
	}
	prior := requestedConstraint(input)
	if !prior.product {
		prior.expression = terms(input)
		prior.italian = it
	}
	if len(prior.expression) == 0 || len(prior.expression) > 16 || !containsWords(terms(output), words) || containsWords(prior.expression, words) {
		return current
	}
	// Only user words enter retrieval. Earlier assistant prose cannot supply
	// a passage, a product, or the value of an attribute.
	prior.qualifier = words
	return prior
}

// Return a verbatim sentence containing the complete request. Do not mix
// adjacent catalogue rows or the two sides of an unrelated paragraph.
var sentenceBreak = regexp.MustCompile(`[.!?](?:[[:space:]]+|$)|[\r\n]+`)

func (c evidenceConstraint) excerpt(text string) string {
	start := 0
	for _, end := range sentenceBreak.FindAllStringIndex(text, -1) {
		if hit := c.matchSentence(text[start:end[1]]); hit != "" {
			return hit
		}
		start = end[1]
	}
	return c.matchSentence(text[start:])
}

func (c evidenceConstraint) matchSentence(text string) string {
	words := terms(text)
	if len(words) <= len(c.expression) || !containsWords(words, c.expression) || len(c.qualifier) > 0 && !containsWords(words, c.qualifier) {
		return ""
	}
	return strings.TrimSpace(text)
}

// A colour alone cannot establish a compound attribute. Require the exact
// released value and, after narrowing, a matching product context.
func (c evidenceConstraint) matchesProduct(p productDetailOut, a assertion) bool {
	if p.SelectedVariant != "" || a.Variant != "" {
		return false
	}
	if len(c.qualifier) > 0 && !containsWords(terms(p.Title), c.qualifier) && !containsWords(terms(p.Subcategory), c.qualifier) && !containsWords(terms(p.Category), c.qualifier) {
		return false
	}
	if a.Kind == "identity" && slices.Equal(terms(p.Title), c.expression) {
		return true
	}
	for _, f := range p.Features {
		if f.Conflict || f.ReleaseID == "" || f.Numeric || !slices.Equal(terms(f.Raw), c.expression) {
			continue
		}
		if a.Kind == "identity" || a.Value == f.Raw && slices.Contains([]string{f.Feature.ID, f.Feature.Name, f.Feature.Key}, a.Field) {
			return true
		}
	}
	return false
}

// Two windows can end in the same sentence with one starting mid-word.
// Deduplicate only the rendered fallback. The proposal can still cite either
// source by its own ID, and agreement still requires separate documents.
func (s *seenIndex) fallbackPassages(cited map[string]bool) []string {
	var ids []string
next:
	for i, id := range s.direct {
		if len(s.constraint.expression) == 0 && i >= 3 {
			break
		}
		if cited[id] {
			continue
		}
		if len(s.constraint.expression) > 0 {
			quote := *s.sources[id].Snippet
			for other := range cited {
				if strings.HasSuffix(*s.sources[other].Snippet, quote) {
					continue next
				}
			}
			for j, other := range ids {
				previous := *s.sources[other].Snippet
				if strings.HasSuffix(previous, quote) {
					continue next
				}
				if strings.HasSuffix(quote, previous) {
					ids[j] = id
					continue next
				}
			}
		}
		if len(ids) < 3 {
			ids = append(ids, id)
		}
	}
	return ids
}

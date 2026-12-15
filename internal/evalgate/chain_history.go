package evalgate

import (
	"cmp"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/alessiosavi/go-knowledge-graph/internal/conversation"
)

const (
	HistoryWebUI       = "webui"
	HistoryCommerce    = "commerce"
	evalHistoryEntries = 6
	evalHistoryChars   = 1000
	evalHistoryBytes   = 4096
)

type HistoryEvidence struct {
	Role   string `json:"role"`
	SHA256 string `json:"sha256"`
	Bytes  int    `json:"bytes"`
}

func (h *HistoryEvidence) UnmarshalJSON(raw []byte) error {
	type evidence HistoryEvidence
	// A missing or null byte count must differ even from an empty entry.
	decoded := evidence{Bytes: -1}
	if err := json.Unmarshal(raw, &decoded); err != nil {
		return err
	}
	*h = HistoryEvidence(decoded)
	return nil
}

func HistoryWindow(profile string, history []conversation.HistoryTurn) ([]conversation.HistoryTurn, []HistoryEvidence, error) {
	var window []conversation.HistoryTurn
	switch profile {
	case HistoryWebUI:
		window = evalWebUIHistory(history)
	case HistoryCommerce:
		window = evalCommerceHistory(history)
	default:
		return nil, nil, fmt.Errorf("unknown history profile %q", profile)
	}
	// Match the Responses handler's history limits before making a request.
	if len(window) > evalHistoryEntries {
		return nil, nil, errors.New("profile history exceeds the Responses entry limit")
	}
	evidence := make([]HistoryEvidence, 0, len(window))
	total := 0
	for _, turn := range window {
		if (turn.Role != "user" && turn.Role != "assistant") || !utf8.ValidString(turn.Text) ||
			utf8.RuneCountInString(turn.Text) > evalHistoryChars {
			return nil, nil, errors.New("profile produced an invalid Responses history entry")
		}
		total += len(turn.Text)
		evidence = append(evidence, HistoryEvidence{Role: turn.Role,
			SHA256: fmt.Sprintf("%x", sha256.Sum256([]byte(turn.Text))), Bytes: len(turn.Text)})
	}
	if total > evalHistoryBytes {
		return nil, nil, errors.New("profile history exceeds the Responses byte limit")
	}
	return window, evidence, nil
}

// ChainReplay reconstructs the bounded request history from recorded replies.
type ChainReplay struct {
	Failed  bool
	history []conversation.HistoryTurn
}

func (c *ChainReplay) Window(profile string) ([]conversation.HistoryTurn, []HistoryEvidence, error) {
	return HistoryWindow(profile, c.history)
}

func (c *ChainReplay) Remember(profile, user, assistant string) {
	if profile == HistoryCommerce {
		// The Commerce client normalizes texts in _remember before _graph_history.
		user = strings.Join(strings.FieldsFunc(user, evalPythonSpace), " ")
		assistant = strings.Join(strings.FieldsFunc(assistant, evalPythonSpace), " ")
	}
	if profile != HistoryCommerce || user != "" {
		c.history = append(c.history, conversation.HistoryTurn{Role: "user", Text: user})
	}
	if assistant != "" {
		c.history = append(c.history, conversation.HistoryTurn{Role: "assistant", Text: assistant})
	}
	// Both clients cap the conversation at six entries before deriving a window.
	c.history = c.history[max(0, len(c.history)-evalHistoryEntries):]
}

// evalWebUIHistory ports boundedAnswerHistory from internal/webui/assets/app.js.
func evalWebUIHistory(history []conversation.HistoryTurn) []conversation.HistoryTurn {
	window := slices.Clone(history[max(0, len(history)-evalHistoryEntries):])
	total := 0
	for i, turn := range window {
		text := []rune(turn.Text)
		window[i].Text = string(text[:min(len(text), evalHistoryChars)])
		total += len(window[i].Text)
	}
	for total > evalHistoryBytes {
		total -= len(window[0].Text)
		window = window[1:]
	}
	return window
}

// evalCommerceHistory ports _graph_history from commerce-agent/document_graph.py.
// The runner constructs typed entries, so the Python mapping checks are implicit.
func evalCommerceHistory(history []conversation.HistoryTurn) []conversation.HistoryTurn {
	first := max(0, len(history)-evalHistoryEntries)
	recent := make([]int, 0, evalHistoryEntries+1)
	hasUser := false
	for i := first; i < len(history); i++ {
		recent = append(recent, i)
		hasUser = hasUser || history[i].Role == "user"
	}
	if !hasUser {
		for i := first - 1; i >= 0; i-- {
			if history[i].Role == "user" {
				recent = append(recent, i)
				break
			}
		}
	}
	// Reserve bytes for the newest user text first, then for assistant text.
	slices.SortFunc(recent, func(i, j int) int {
		if history[i].Role != history[j].Role {
			if history[i].Role == "user" {
				return -1
			}
			return 1
		}
		return cmp.Compare(j, i)
	})
	retained := make(map[int]conversation.HistoryTurn, evalHistoryEntries)
	remaining := evalHistoryBytes
	for _, i := range recent {
		turn := history[i]
		if utf8.RuneCountInString(turn.Text) > evalHistoryChars {
			turn.Text = clipEvalCommerceHistoryText(turn.Text)
			if turn.Text == "" {
				continue
			}
		}
		if size := len(turn.Text); size <= remaining {
			remaining -= size
			retained[i] = turn
			if len(retained) == evalHistoryEntries {
				break
			}
		}
	}
	slices.Sort(recent)
	window := make([]conversation.HistoryTurn, 0, len(retained))
	for _, i := range recent {
		if turn, ok := retained[i]; ok {
			window = append(window, turn)
		}
	}
	return window
}

// clipEvalCommerceHistoryText ports _clip_history_text from document_graph.py.
func clipEvalCommerceHistoryText(text string) string {
	characters := []rune(strings.TrimFunc(text, evalPythonSpace))
	if len(characters) <= evalHistoryChars {
		return string(characters)
	}
	const marker = " … "
	limit := evalHistoryChars - utf8.RuneCountInString(marker)
	head := characters[:evalHistoryChars+1]
	tail := characters[len(characters)-(evalHistoryChars+1):]
	var heads, tails []int
	for _, space := range evalPythonSpaceRuns(head) {
		heads = append(heads, space[0])
	}
	for _, space := range evalPythonSpaceRuns(tail) {
		if space[1] < len(tail) {
			tails = append(tails, len(tail)-space[1])
		}
	}
	if len(heads) > 0 && len(tails) > 0 && heads[0]+tails[len(tails)-1] <= limit {
		headLimit := min(max(limit/2, heads[0]), limit-tails[len(tails)-1])
		index, found := slices.BinarySearch(heads, headLimit)
		if !found {
			index--
		}
		start := heads[index]
		for _, end := range tails {
			if end <= limit-start {
				return string(characters[:start]) + marker + string(characters[len(characters)-end:])
			}
		}
	}
	// When two whole words exceed the limit, prefer the ending words.
	if len(tails) > 0 {
		return string(characters[len(characters)-tails[0]:])
	}
	if len(heads) > 0 {
		return string(characters[:heads[len(heads)-1]])
	}
	return ""
}

func evalPythonSpace(r rune) bool {
	// Python str.strip and re \s include these four control characters.
	return unicode.IsSpace(r) || (r >= 0x1c && r <= 0x1f)
}

func evalPythonSpaceRuns(text []rune) [][2]int {
	var runs [][2]int
	for i := 0; i < len(text); {
		if !evalPythonSpace(text[i]) {
			i++
			continue
		}
		start := i
		for i < len(text) && evalPythonSpace(text[i]) {
			i++
		}
		runs = append(runs, [2]int{start, i})
	}
	return runs
}

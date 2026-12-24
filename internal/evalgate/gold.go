package evalgate

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/alessiosavi/go-knowledge-graph/internal/answermarks"
)

type Gold struct {
	RowID               string     `json:"row_id"`
	Absolute            bool       `json:"absolute"`
	Expect              string     `json:"expect"`
	MustAny             []string   `json:"must_any"`
	MustNot             []string   `json:"must_not"`
	ReadingsAll         [][]string `json:"readings_all"`
	CiteGroups          [][]string `json:"cite_groups"`
	Alternatives        string     `json:"alternatives"`
	MinDistinctEligible int        `json:"min_distinct_eligible,omitempty"`
	EligibleProductIDs  []string   `json:"eligible_product_ids,omitempty"`
}

func LoadGold(r io.Reader) (map[string]Gold, error) {
	gold := make(map[string]Gold)
	err := readJSONLines(r, func(raw []byte) error {
		var entry Gold
		wire := struct {
			*Gold
			Absolute *bool `json:"absolute"`
		}{Gold: &entry}
		if err := json.Unmarshal(raw, &wire); err != nil {
			return errors.New("invalid gold JSON or field type")
		}
		if wire.Absolute == nil {
			return errors.New("gold requires a boolean absolute field")
		}
		entry.Absolute = *wire.Absolute
		if entry.RowID == "" || !slices.Contains([]string{"cards", "ask_back", "no_cards"}, entry.Expect) ||
			!slices.Contains([]string{"any", "none"}, entry.Alternatives) {
			return errors.New("gold requires row_id, expect and alternatives")
		}
		eligible := make(map[string]bool, len(entry.EligibleProductIDs))
		for _, id := range entry.EligibleProductIDs {
			if strings.TrimSpace(id) == "" || eligible[id] {
				return errors.New("gold eligible_product_ids must be distinct and nonempty")
			}
			eligible[id] = true
		}
		if entry.MinDistinctEligible < 0 || entry.MinDistinctEligible > len(eligible) {
			return errors.New("gold min_distinct_eligible exceeds the frozen eligible set or is negative")
		}
		for i, group := range entry.CiteGroups {
			if len(group) > 0 && !slices.ContainsFunc(group, func(id string) bool {
				return !strings.HasPrefix(strings.TrimSpace(id), "record:")
			}) {
				return fmt.Errorf("gold citation group %d contains only record: IDs. Use returned passage chunk IDs or migrate record citations to Spec C", i+1)
			}
		}
		if _, ok := gold[entry.RowID]; ok {
			return errors.New("duplicate gold row")
		}
		gold[entry.RowID] = entry
		return nil
	})
	if err != nil {
		return nil, err
	}
	return gold, nil
}

// GoldPass evaluates the rendered answer and checks citation groups against
// markers in the original reply. Each reading needs its own group match.
func GoldPass(row Row, gold Gold) bool {
	products := row.Response.Products
	if row.Error || (gold.Alternatives == "none" && len(row.Response.Alternatives) != 0) {
		return false
	}
	switch gold.Expect {
	case "cards":
		if len(products) == 0 {
			return false
		}
	case "ask_back":
		if !askBack(row) {
			return false
		}
	case "no_cards":
		if len(products) != 0 {
			return false
		}
	default:
		return false
	}
	if gold.Alternatives != "none" && gold.Alternatives != "any" {
		return false
	}

	if gold.MinDistinctEligible > 0 {
		eligible := make(map[string]bool, len(gold.EligibleProductIDs))
		for _, id := range gold.EligibleProductIDs {
			eligible[id] = true
		}
		var distinct int
		for _, card := range products {
			if eligible[card.ProductID] {
				distinct++
				delete(eligible, card.ProductID)
			}
		}
		if distinct < gold.MinDistinctEligible {
			return false
		}
	}
	if len(gold.MustAny) != 0 && len(products) == 0 {
		return false
	}
	for _, card := range products {
		title := normalizeText(card.Title)
		if matchesToken(title, gold.MustNot) || len(gold.MustAny) != 0 && !matchesToken(title, gold.MustAny) {
			return false
		}
	}
	answer := normalizeText(row.Response.OutputText)
	for _, reading := range gold.ReadingsAll {
		if !matchesToken(answer, reading) {
			return false
		}
	}
	if len(gold.CiteGroups) == 0 {
		return true
	}
	returned := make(map[string]bool, len(row.Response.Passages))
	for _, passage := range row.Response.Passages {
		if passage.ChunkID != "" {
			returned[passage.ChunkID] = true
		}
	}
	cited := make(map[string]bool)
	answermarks.ScanResponse(row.PreCleaningReply, evidenceResolver(row.VisibleEvidence, returned), func(marker answermarks.Citation, kind answermarks.Kind) {
		if returned[marker.ChunkID] {
			cited[marker.ChunkID] = true
		}
		if kind == answermarks.Past && marker.ProductID != "" {
			cited[marker.ProductID] = true
		}
	})
	for _, group := range gold.CiteGroups {
		if !slices.ContainsFunc(group, func(id string) bool { return cited[id] }) {
			return false
		}
	}
	return true
}

func normalizeText(s string) string {
	return strings.Join(strings.Fields(strings.ToLower(s)), " ")
}

func matchesToken(text string, tokens []string) bool {
	return slices.ContainsFunc(tokens, func(token string) bool {
		token = normalizeText(token)
		if token == "" {
			return false
		}
		for offset := 0; offset < len(text); {
			start := strings.Index(text[offset:], token)
			if start == -1 {
				return false
			}
			start += offset
			before, _ := utf8.DecodeLastRuneInString(text[:start])
			after, _ := utf8.DecodeRuneInString(text[start+len(token):])
			if !wordRune(before) && !wordRune(after) {
				return true
			}
			_, size := utf8.DecodeRuneInString(text[start:])
			offset = start + size
		}
		return false
	})
}

func wordRune(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsNumber(r) || unicode.IsMark(r)
}

func askBack(row Row) bool {
	return len(row.Response.Products) == 0 && strings.HasSuffix(strings.TrimSpace(row.Response.OutputText), "?")
}

package search

import (
	"maps"
	"strings"

	"github.com/alessiosavi/go-knowledge-graph/internal/graph"
)

// SameTextDescription describes passage references on the search tools.
const SameTextDescription = "same_text lists other passages with the same text, which you can open with get_chunks to see their own documents, pages and products."

// ChunkSameTextLeg names the evaluation override for passage grouping.
const ChunkSameTextLeg = "chunk_same_text"

const maxSameTextRefs = 20

// EvalLegSettings records the default grouping behavior alongside explicit overrides.
func EvalLegSettings(overrides map[string]bool) map[string]bool {
	settings := map[string]bool{ChunkSameTextLeg: true}
	maps.Copy(settings, overrides)
	return settings
}

// groupSameText compacts passages in ranked order, keeping the first hit
// for each text and recording later candidates on it.
func groupSameText(hits []Hit, rows map[string]graph.ChunkSearchRow) []Hit {
	byText := make(map[string]int, len(hits))
	grouped := hits[:0]
	for _, hit := range hits {
		key := normalizePassageText(rows[hit.ID].Text)
		if index, exists := byText[key]; exists {
			first := &grouped[index]
			first.SameTextTotal++
			if len(first.SameText) < maxSameTextRefs {
				first.SameText = append(first.SameText, PassageReference{ID: hit.ID, DocID: hit.DocID, Title: hit.Title})
			}
			continue
		}
		byText[key] = len(grouped)
		grouped = append(grouped, hit)
	}
	return grouped
}

func normalizePassageText(text string) string {
	before, after, found := strings.Cut(text, "<!--")
	if found {
		var stripped strings.Builder
		for found {
			_, rest, closed := strings.Cut(after, "-->")
			if !closed {
				break
			}
			stripped.WriteString(before)
			text = rest
			before, after, found = strings.Cut(text, "<!--")
		}
		stripped.WriteString(text)
		text = stripped.String()
	}
	var collapsed strings.Builder
	collapsed.Grow(len(text))
	for word := range strings.FieldsSeq(text) {
		if collapsed.Len() != 0 {
			collapsed.WriteByte(' ')
		}
		collapsed.WriteString(word)
	}
	return collapsed.String()
}

package agent

import (
	"cmp"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/alessiosavi/go-knowledge-graph/internal/answermarks"
	"github.com/alessiosavi/go-knowledge-graph/internal/productobs"
)

const maxAnswerCitations = 10

type markResult struct {
	Products, Alternatives, Chunks []string
	NotReturned                    int
	Spans                          [][2]int
	json                           bool
	passages                       []passageMarker
	pastProducts                   []string
}

type passageMarker struct {
	start   int
	chunkID string
}

func resolveAnswerMarks(text string, seen *seenIndex, maxProducts int) markResult {
	var result markResult
	if seen == nil {
		seen = newSeenIndex()
	}
	productKinds := make(map[string]answermarks.Kind)
	cite := func(citation answermarks.Citation, kind answermarks.Kind) {
		switch product := citation.ProductID; {
		case product != "":
			if previous, cited := productKinds[product]; cited && previous >= kind {
				return
			}
			productKinds[product] = kind
			switch kind {
			case answermarks.Past:
				result.pastProducts = append(result.pastProducts, product)
			case answermarks.Alternative:
				result.Alternatives = append(result.Alternatives, product)
			case answermarks.Match:
				result.Products = append(result.Products, product)
			}
		case citation.ChunkID != "":
			if len(result.Chunks) < maxAnswerCitations && !slices.Contains(result.Chunks, citation.ChunkID) {
				result.Chunks = append(result.Chunks, citation.ChunkID)
			}
		default:
			result.NotReturned++
		}
	}

	resolver := answermarks.Resolver{
		Exact: func(id string) answermarks.Citation {
			if product, ok := seen.Product(id); ok {
				return answermarks.Citation{ProductID: product}
			}
			if seen.Chunk(id) {
				return answermarks.Citation{ChunkID: id}
			}
			return answermarks.Citation{}
		},
		PrefixSuffix: func(id string) answermarks.Citation {
			product := seen.graphProducts[id]
			if product == "" {
				if exact, ok := seen.Product(id); ok && exact == id {
					if _, err := productobs.ProductStoreFromID(exact); err == nil {
						product = exact
					}
				}
			}
			if product != "" {
				return answermarks.Citation{ProductID: product}
			}
			if seen.Chunk(id) {
				return answermarks.Citation{ChunkID: id}
			}
			return answermarks.Citation{}
		},
		KnownIDs: seen.KnownIDs,
		IsStore: func(store string) bool {
			_, ok := seen.productStores[store]
			return ok
		},
	}
	result.Spans, result.json = answermarks.ScanResponseMarkers(text, resolver, func(start int, citation answermarks.Citation, kind answermarks.Kind) {
		if citation.ChunkID != "" {
			result.passages = append(result.passages, passageMarker{start: start, chunkID: citation.ChunkID})
		}
		cite(citation, kind)
	})

	// Past citations take precedence over matches, and matches over alternatives.
	result.Products = slices.DeleteFunc(result.Products, func(id string) bool {
		return productKinds[id] == answermarks.Past
	})
	result.Alternatives = slices.DeleteFunc(result.Alternatives, func(id string) bool {
		return productKinds[id] != answermarks.Alternative
	})
	result.capProducts(maxProducts)
	return result
}

func (m *markResult) capProducts(limit int) {
	m.Products = m.Products[:min(len(m.Products), limit)]
	m.Alternatives = m.Alternatives[:min(len(m.Alternatives), limit-len(m.Products))]
}

var standaloneAnswerID = regexp.MustCompile(answermarks.GraphIDPattern)

func (m markResult) summary(text string) string {
	if m.json {
		out, _ := cutSummarySpans(text, m.Spans)
		return out
	}
	// Cleaning must leave something to read.
	if cleaned := cleanSummary(replaceLeftoverLabels(text, m.Spans)); strings.ContainsFunc(cleaned, summaryWordRune) {
		return cleaned
	}
	return cleanSummary(text, m.Spans)
}

// replaceLeftoverLabels handles citation groups the resolver could not match.
// Readable labels replace their group; the other groups join the spans to
// remove. Text without such groups is returned as it is.
func replaceLeftoverLabels(text string, spans [][2]int) (string, [][2]int) {
	if !strings.Contains(text, "[[") {
		return text, spans
	}
	literal := make([]byte, len(text))
	markPlainMarkdown(text, literal, nil, true)
	edits := unresolvedAskMarkers(text, literal, spans)
	if len(edits) == 0 {
		return text, spans
	}
	for i, edit := range edits {
		// A group between two spaces takes one of them along.
		if edit.label == "" && edit.start > 0 && text[edit.start-1] == ' ' && edit.end < len(text) && text[edit.end] == ' ' {
			edits[i].end++
		}
	}
	for _, span := range spans {
		edits = append(edits, askMarkerEdit{start: span[0], end: span[1]})
	}
	slices.SortFunc(edits, func(a, b askMarkerEdit) int { return cmp.Compare(a.start, b.start) })
	var out strings.Builder
	remove := make([][2]int, 0, len(edits))
	last := 0
	for _, edit := range edits {
		out.WriteString(text[last:edit.start])
		start := out.Len()
		if edit.label != "" {
			out.WriteString(edit.label)
		} else {
			out.WriteString(text[edit.start:edit.end])
			remove = append(remove, [2]int{start, out.Len()})
		}
		last = edit.end
	}
	out.WriteString(text[last:])
	return out.String(), remove
}

func cleanSummary(text string, spans [][2]int) string {
	return cleanSummaryExcept(text, spans, nil)
}

func cleanSummaryExcept(text string, spans [][2]int, evidenceIDs map[string]bool) string {
	text, gaps := cutSummarySpans(text, spans)
	var ids [][2]int
	for _, match := range standaloneAnswerID.FindAllStringIndex(text, -1) {
		before, _ := utf8.DecodeLastRuneInString(text[:match[0]])
		after, _ := utf8.DecodeRuneInString(text[match[1]:])
		if !summaryWordRune(before) && !summaryWordRune(after) && !evidenceIDs[text[match[0]:match[1]]] {
			ids = append(ids, [2]int{match[0], match[1]})
		}
	}
	if len(ids) > 0 {
		// Carry the mark boundaries through the second removal so spacing
		// elsewhere in the model's Markdown stays intact.
		for _, gap := range gaps {
			ids = append(ids, [2]int{gap, gap})
		}
		slices.SortFunc(ids, func(a, b [2]int) int { return cmp.Compare(a[0], b[0]) })
		text, gaps = cutSummarySpans(text, ids)
	}

	var out strings.Builder
	last := 0
	for _, gap := range gaps {
		if gap < last {
			continue
		}
		start, end := gap, gap
		for start > last && text[start-1] == ' ' {
			start--
		}
		for end < len(text) && text[end] == ' ' {
			end++
		}
		if start == end || end == len(text) || !strings.ContainsRune(".,;:!?)]", rune(text[end])) {
			continue
		}
		before, _ := utf8.DecodeLastRuneInString(text[:start])
		if start == 0 || unicode.IsSpace(before) {
			previous := strings.LastIndexFunc(text[:start], func(r rune) bool {
				return r == '\r' || r == '\n' || !unicode.IsSpace(r)
			})
			if previous >= 0 && text[previous] != '\r' && text[previous] != '\n' {
				continue
			}
			start = gap // Keep the original indentation before the mark.
		}
		out.WriteString(text[last:start])
		last = end
	}
	out.WriteString(text[last:])
	return out.String()
}

func summaryWordRune(r rune) bool {
	return r == '_' || unicode.IsLetter(r) || unicode.IsNumber(r) || unicode.IsMark(r)
}

// cutSummarySpans removes sorted byte ranges and records where they were removed.
func cutSummarySpans(text string, spans [][2]int) (string, []int) {
	if len(spans) == 0 {
		return text, nil
	}
	var out strings.Builder
	gaps := make([]int, 0, len(spans))
	last := 0
	for _, span := range spans {
		if span[0] >= last {
			out.WriteString(text[last:span[0]])
			gaps = append(gaps, out.Len())
		}
		last = max(last, span[1])
	}
	out.WriteString(text[last:])
	return out.String(), gaps
}

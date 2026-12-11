package agent

import (
	"bytes"
	"cmp"
	"encoding/json"
	"iter"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/alessiosavi/go-knowledge-graph/internal/productobs"
)

const (
	maxAnswerCitations = 10
	alternativePrefix  = "!alt:"
)

type markResult struct {
	Products, Alternatives, Chunks []string
	NotReturned                    int
	Spans                          [][2]int
	json                           bool
}

func resolveMarks(text string, seen *seenIndex, maxProducts int) markResult {
	return scanMarks(text, seen, maxProducts, false)
}

var jsonStringLiteral = regexp.MustCompile(`"(?:[^"\\]|\\.)*"`)

func resolveResponseMarks(text string, seen *seenIndex, maxProducts int) markResult {
	isJSON := json.Valid([]byte(text))
	if isJSON {
		// Keep byte offsets while limiting markers to string values. A bracket
		// pair in JSON syntax can look like a marker, including arrays of numbers.
		values := bytes.Repeat([]byte{'\n'}, len(text))
		for _, match := range jsonStringLiteral.FindAllStringIndex(text, -1) {
			start, end := match[0], match[1]
			if strings.HasPrefix(strings.TrimLeft(text[end:], " \t\r\n"), ":") {
				continue // Object key.
			}
			copy(values[start+1:end-1], text[start+1:end-1])
		}
		text = string(values)
	}
	result := scanMarks(text, seen, maxProducts, true)
	result.json = isJSON
	return result
}

// scanMarks resolves only exact IDs from tool results. An unterminated group
// stops at the next group opener or the first token that cannot be resolved.
func scanMarks(text string, seen *seenIndex, maxProducts int, strict bool) markResult {
	var result markResult
	if seen == nil {
		seen = newSeenIndex()
	}
	productIsMatch := make(map[string]bool)
	cite := func(id string, alternative bool) bool {
		switch product, ok := seen.Product(id); {
		case ok:
			isMatch, cited := productIsMatch[product]
			if cited && (alternative || isMatch) {
				return true
			}
			productIsMatch[product] = !alternative
			if alternative {
				result.Alternatives = append(result.Alternatives, product)
			} else {
				result.Products = append(result.Products, product)
			}
		case seen.Chunk(id):
			if len(result.Chunks) < maxAnswerCitations && !slices.Contains(result.Chunks, id) {
				result.Chunks = append(result.Chunks, id)
			}
		default:
			return false
		}
		return true
	}

	var candidates []string

	for offset := 0; offset < len(text); {
		remaining := text[offset:]
		lineEnd := strings.IndexAny(remaining, "\r\n")
		if lineEnd < 0 {
			lineEnd = len(remaining)
		}
		content := remaining[:lineEnd]
		closingPossible := true
		for pos := 0; pos < len(content); {
			open := strings.Index(content[pos:], "[[")
			if open < 0 {
				break
			}
			start := pos + open
			pos = start + 2

			trimmed := strings.TrimLeftFunc(content[pos:], unicode.IsSpace)
			alternative := len(trimmed) >= len(alternativePrefix) && strings.EqualFold(trimmed[:len(alternativePrefix)], alternativePrefix)
			if alternative {
				pos = len(content) - len(trimmed) + len(alternativePrefix)
			}

			if closingPossible {
				closeAt := strings.Index(content[pos:], "]]")
				nextOpen := strings.Index(content[pos:], "[[")
				if closeAt < 0 {
					closingPossible = false
				} else if nextOpen < 0 || nextOpen > closeAt {
					// A group closes at its own "]]"; a later group's close leaves it unterminated.
					end := pos + closeAt
					group := content[pos:end]
					pos = end + 2
					if strict {
						if id, ok := recoverResponseMarker(group, seen); ok {
							cite(id, alternative)
							result.Spans = append(result.Spans, [2]int{offset + start, offset + pos})
							continue
						}
					}
					tokens := strings.FieldsFuncSeq(group, markSeparator)
					if strict && !validResponseMarkerGroup(tokens) {
						continue
					}
					for token := range tokens {
						if !cite(token, alternative) {
							result.NotReturned++
						}
					}
					result.Spans = append(result.Spans, [2]int{offset + start, offset + pos})
					continue
				}
			}

			if candidates == nil {
				candidates = slices.DeleteFunc(seen.KnownIDs(), func(id string) bool {
					return id == "" || strings.ContainsFunc(id, markSeparator) || strict && !validResponseMarkerID(id)
				})
				slices.SortFunc(candidates, func(a, b string) int { return cmp.Compare(len(b), len(a)) })
			}
			resolved := false
			for pos < len(content) && !strings.HasPrefix(content[pos:], "[[") {
				next, size := utf8.DecodeRuneInString(content[pos:])
				if markSeparator(next) {
					pos += size
					continue
				}
				id := leadingSeenID(content[pos:], candidates)
				if id == "" {
					break
				}
				cite(id, alternative)
				resolved = true
				pos += len(id)
			}
			if !strict || resolved {
				result.Spans = append(result.Spans, [2]int{offset + start, offset + pos})
			}
		}
		offset += lineEnd + 1
	}
	// A match anywhere takes precedence before either card list is capped.
	result.Alternatives = slices.DeleteFunc(result.Alternatives, func(id string) bool {
		return productIsMatch[id]
	})
	result.Products = result.Products[:min(len(result.Products), maxProducts)]
	result.Alternatives = result.Alternatives[:min(len(result.Alternatives), maxProducts-len(result.Products))]
	return result
}

// recoverResponseMarker resolves a one-id group in two shapes models write that
// the strict grammar drops: an id followed by a "|name" label without brackets
// or commas, and a graph id prefixed with its own product's store. It applies
// only when the id resolves; an exact id is left to the normal path.
func recoverResponseMarker(group string, seen *seenIndex) (string, bool) {
	id := strings.TrimSpace(group)
	if seenMarker(id, seen) {
		return "", false
	}
	if before, label, found := strings.Cut(id, "|"); found {
		if strings.ContainsAny(label, "[],") {
			return "", false
		}
		id = strings.TrimSpace(before)
	}
	if id == "" || strings.ContainsFunc(id, markSeparator) {
		return "", false
	}
	if seenMarker(id, seen) {
		return id, true
	}
	store, graphID, found := strings.Cut(id, ":")
	if !found || !responseGraphProductID.MatchString(graphID) {
		return "", false
	}
	product, ok := seen.Product(graphID)
	if !ok {
		return "", false
	}
	if owner, err := productobs.ProductStoreFromID(product); err != nil || owner != store {
		return "", false
	}
	return graphID, true
}

func seenMarker(id string, seen *seenIndex) bool {
	_, ok := seen.Product(id)
	return ok || seen.Chunk(id)
}

func validResponseMarkerGroup(tokens iter.Seq[string]) bool {
	found := false
	for token := range tokens {
		if !validResponseMarkerID(token) {
			return false
		}
		found = true
	}
	return found
}

func validResponseMarkerID(id string) bool {
	if strings.ContainsFunc(id, unicode.IsControl) {
		return false
	}
	if strings.Contains(id, ":") {
		_, err := productobs.ProductStoreFromID(id)
		return err == nil
	}
	return responseGraphMarkerID.MatchString(id)
}

func markSeparator(r rune) bool {
	return r == ',' || r == '[' || r == ']' || unicode.IsSpace(r)
}

func leadingSeenID(text string, candidates []string) string {
	for _, id := range candidates {
		if !strings.HasPrefix(text, id) {
			continue
		}
		suffix := text[len(id):]
		if suffix == "" {
			return id
		}
		next, size := utf8.DecodeRuneInString(suffix)
		if markSeparator(next) {
			return id
		}
		if strings.ContainsRune(".;:!?)", next) {
			after, size := utf8.DecodeRuneInString(suffix[size:])
			if size == 0 || markSeparator(after) {
				return id
			}
		}
		// Candidates are longest first. A bad boundary ends the match.
		break
	}
	return ""
}

const answerGraphMarkerPattern = `[[:xdigit:]]{32}(?:-c[0-9]+)?`

var (
	standaloneAnswerID    = regexp.MustCompile(answerGraphMarkerPattern)
	responseGraphMarkerID = regexp.MustCompile(`^` + answerGraphMarkerPattern + `$`)
	// A graph product id: a graph marker without the chunk suffix.
	responseGraphProductID = regexp.MustCompile(`^[[:xdigit:]]{32}$`)
)

func (m markResult) summary(text string) string {
	if m.json {
		out, _ := cutSummarySpans(text, m.Spans)
		return out
	}
	return cleanSummary(text, m.Spans)
}

func cleanSummary(text string, spans [][2]int) string {
	text, gaps := cutSummarySpans(text, spans)
	var ids [][2]int
	for _, match := range standaloneAnswerID.FindAllStringIndex(text, -1) {
		before, _ := utf8.DecodeLastRuneInString(text[:match[0]])
		after, _ := utf8.DecodeRuneInString(text[match[1]:])
		if !summaryWordRune(before) && !summaryWordRune(after) {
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

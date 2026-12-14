// Package answermarks scans the citation markers in raw answer text.
package answermarks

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

const alternativePrefix = "!alt:"

// Citation identifies a product or chunk. An empty citation is unresolved.
type Citation struct {
	ProductID string
	ChunkID   string
}

// Resolver supplies the IDs visible to a caller. Exact resolves a complete
// token. PrefixSuffix resolves an ID after a stray prefix has been stripped.
// KnownIDs and IsStore are optional and support malformed-marker recovery.
type Resolver struct {
	Exact        func(string) Citation
	PrefixSuffix func(string) Citation
	KnownIDs     func() []string
	IsStore      func(string) bool
}

func (r Resolver) resolve(token string, recoverPrefix bool) Citation {
	citation := r.Exact(token)
	if citation == (Citation{}) && recoverPrefix {
		return r.recover(token)
	}
	return citation
}

// Scan visits legacy answer citations and returns the byte spans of markers.
func Scan(text string, resolver Resolver, cite func(Citation, bool)) [][2]int {
	return scan(text, resolver, cite, false)
}

var jsonStringLiteral = regexp.MustCompile(`"(?:[^"\\]|\\.)*"`)

// ScanResponse visits Responses citations in source order and returns their
// byte spans and whether the original reply is JSON.
func ScanResponse(text string, resolver Resolver, cite func(Citation, bool)) (spans [][2]int, isJSON bool) {
	isJSON = json.Valid([]byte(text))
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
	return scan(text, resolver, cite, true), isJSON
}

// ResponseTokens returns the citations in closed Responses markers in source
// order. It reads raw IDs without a live index of visible evidence.
func ResponseTokens(text string) []Citation {
	exact := func(id string) Citation {
		if strings.ContainsRune(id, ':') {
			return Citation{ProductID: id}
		}
		return Citation{ChunkID: id}
	}
	resolver := Resolver{
		Exact: exact,
		PrefixSuffix: func(id string) Citation {
			if strings.ContainsFunc(id, IsSeparator) || !validResponseMarkerID(id) {
				return Citation{}
			}
			return exact(id)
		},
	}
	var citations []Citation
	ScanResponse(text, resolver, func(citation Citation, _ bool) {
		citations = append(citations, citation)
	})
	return citations
}

// An unterminated group stops at the next group opener or the first token that
// cannot be resolved. Responses can recover prefixed IDs in closed groups.
func scan(text string, resolver Resolver, cite func(Citation, bool), strict bool) (spans [][2]int) {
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
					tokens := strings.FieldsFuncSeq(group, IsSeparator)
					pos = end + 2
					if strict && !validResponseMarkerGroup(tokens) {
						citations := recoverResponseMarkerGroup(group, resolver)
						if len(citations) == 0 {
							continue
						}
						for _, citation := range citations {
							cite(citation, alternative)
						}
					} else {
						for token := range tokens {
							cite(resolver.resolve(token, strict), alternative)
						}
					}
					spans = append(spans, [2]int{offset + start, offset + pos})
					continue
				}
			}

			if candidates == nil && resolver.KnownIDs != nil {
				candidates = slices.DeleteFunc(resolver.KnownIDs(), func(id string) bool {
					return id == "" || strings.ContainsFunc(id, IsSeparator) || strict && !validResponseMarkerID(id)
				})
				slices.SortFunc(candidates, func(a, b string) int { return cmp.Compare(len(b), len(a)) })
			}
			resolved := false
			for pos < len(content) && !strings.HasPrefix(content[pos:], "[[") {
				next, size := utf8.DecodeRuneInString(content[pos:])
				if IsSeparator(next) {
					pos += size
					continue
				}
				id := leadingSeenID(content[pos:], candidates)
				if id == "" {
					break
				}
				cite(resolver.Exact(id), alternative)
				resolved = true
				pos += len(id)
			}
			if !strict || resolved {
				spans = append(spans, [2]int{offset + start, offset + pos})
			}
		}
		offset += lineEnd + 1
	}
	return spans
}

// A label with spaces can invalidate the original tokenization. Recover within
// comma entries, leaving the group visible if any entry still fails the grammar.
func recoverResponseMarkerGroup(group string, resolver Resolver) []Citation {
	var citations []Citation
	for entry := range strings.SplitSeq(group, ",") {
		entry = strings.TrimFunc(entry, IsSeparator)
		if entry == "" {
			continue
		}
		tokens := strings.FieldsFuncSeq(entry, IsSeparator)
		if validResponseMarkerGroup(tokens) {
			for token := range tokens {
				citations = append(citations, resolver.resolve(token, true))
			}
			continue
		}
		citation := resolver.recover(entry)
		if citation == (Citation{}) {
			return nil
		}
		citations = append(citations, citation)
	}
	return citations
}

func (r Resolver) recover(token string) Citation {
	const (
		maxMarkerBytes = 512
		maxPrefixCuts  = 4
	)
	if len(token) > maxMarkerBytes {
		return Citation{}
	}
	var strippedStores [maxPrefixCuts]string
	for cut := range strippedStores {
		prefix, suffix, found := strings.Cut(token, ":")
		if !found {
			break
		}
		token = strings.TrimSpace(suffix)
		prefix = strings.TrimSpace(prefix)
		if r.IsStore != nil && r.IsStore(prefix) {
			strippedStores[cut] = prefix
		}
		citation := r.PrefixSuffix(token)
		if product := citation.ProductID; product != "" {
			store, _, _ := strings.Cut(product, ":")
			for _, strippedStore := range strippedStores[:cut+1] {
				if strippedStore != "" && strippedStore != store {
					return Citation{}
				}
			}
			return citation
		}
		if citation.ChunkID != "" {
			return citation
		}
	}
	return Citation{}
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

// IsSeparator reports whether a rune separates tokens in a marker group.
func IsSeparator(r rune) bool {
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
		if IsSeparator(next) {
			return id
		}
		if strings.ContainsRune(".;:!?)", next) {
			after, size := utf8.DecodeRuneInString(suffix[size:])
			if size == 0 || IsSeparator(after) {
				return id
			}
		}
		// Candidates are longest first. A bad boundary ends the match.
		break
	}
	return ""
}

// GraphIDPattern is the token pattern for graph IDs and numbered chunks.
const GraphIDPattern = `[[:xdigit:]]{32}(?:-c[0-9]+)?`

var responseGraphMarkerID = regexp.MustCompile(`^` + GraphIDPattern + `$`)

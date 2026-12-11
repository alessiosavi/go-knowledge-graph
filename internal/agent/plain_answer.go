package agent

import (
	"encoding/json"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/yuin/goldmark/v2/ast"
	"github.com/yuin/goldmark/v2/parser"
	"github.com/yuin/goldmark/v2/text"
)

// plainGraphID matches a graph or document id (32 lowercase hex).
var plainGraphID = regexp.MustCompile(`^[0-9a-f]{32}$`)

// plainAnswerIDs takes IDs from the evidence for this ask. Plain Ask has no
// separate ID-bearing request fields. Free text such as a query, title, SKU
// or feature key does not establish an internal identifier.
func plainAnswerIDs(evidence []EvidenceItem) map[string]bool {
	ids := make(map[string]bool)
	for _, item := range evidence {
		switch item.Tool {
		case "get_product", "get_chunks", "status":
			collectPlainIDs(item.Arguments, ids)
		case "get_entity":
			// The id argument may be an entity key (ordinary words); only a
			// graph-id-shaped selector is an internal identifier.
			var args struct{ ID string }
			if json.Unmarshal(item.Arguments, &args) == nil && plainGraphID.MatchString(args.ID) {
				ids[args.ID] = true
			}
		}
		if item.Tool != "list_features" {
			collectPlainIDs(item.Result, ids)
		}
	}
	return ids
}

func collectPlainIDs(raw json.RawMessage, ids map[string]bool) {
	var value any
	if json.Unmarshal(raw, &value) == nil {
		recordPlainIDs(value, ids)
	}
}

func recordPlainIDs(value any, ids map[string]bool) {
	switch value := value.(type) {
	case []any:
		for _, child := range value {
			recordPlainIDs(child, ids)
		}
	case map[string]any:
		for key, child := range value {
			switch key {
			case "id", "doc_id", "document_id", "chunk_id", "product_id", "selected_variant", "neighbour_of":
				if id, ok := child.(string); ok && id != "" && (key != "product_id" || strings.Contains(id, ":")) {
					ids[id] = true
				}
			case "ids", "chunk_ids", "missing", "truncated", "omitted_for_budget":
				if list, ok := child.([]any); ok {
					for _, entry := range list {
						if id, ok := entry.(string); ok && id != "" {
							ids[id] = true
						}
					}
				}
			case "hits", "products", "product", "pages", "variants", "mentions", "chunks",
				"documents", "nodes", "edges", "facts", "together", "other", "candidates", "rows", "meta":
				recordPlainIDs(child, ids)
			}
		}
	}
}

const (
	plainKeep byte = iota + 1
	plainOmit
)

func projectPlainAnswer(answer string, ids map[string]bool, redactProtected bool) string {
	if len(ids) == 0 {
		return answer
	}
	marks := make([]byte, len(answer))
	if redactProtected && json.Valid([]byte(answer)) {
		for i := range marks {
			marks[i] = plainKeep
		}
	} else if strings.ContainsAny(answer, "[<`~\n\t") || strings.HasPrefix(answer, "    ") {
		markPlainMarkdown(answer, marks, ids)
	}
	out := make([]byte, 0, len(answer))
	for start := 0; start < len(answer); {
		line, _, newline := strings.Cut(answer[start:], "\n")
		end := start + len(line)
		lineMarks := marks[start:end]
		if redactProtected {
			// Caller-selected formats can put citations inside code or link
			// destinations. Remove known citations while retaining the formatting.
			markProtectedPlainCitations(line, lineMarks, ids)
		}
		if markPlainCitations(line, lineMarks, ids) {
			out = appendPlainLine(out, line, lineMarks)
		} else {
			out = append(out, line...)
		}
		if newline {
			out = append(out, '\n')
		}
		start = end + 1
	}
	return string(out)
}

func markPlainMarkdown(answer string, marks []byte, ids map[string]bool) {
	mark := func(start, end int, value byte) {
		for i := start; i < end; i++ {
			marks[i] = value
		}
	}
	keep := func(value text.SingleLineValue) {
		if !value.IsOwned() {
			pos := value.Index()
			mark(pos.Start, pos.Stop, plainKeep)
		}
	}
	source := []byte(answer)
	doc := parser.New().Parse(source)
	_ = ast.Walk(doc, func(n ast.Node, entering bool) (ast.WalkStatus, error) {
		if !entering {
			return ast.WalkContinue, nil
		}
		switch n := n.(type) {
		case *ast.CodeBlock:
			start := strings.LastIndexByte(answer[:n.Pos()], '\n') + 1
			end := n.Pos()
			if n.CodeBlockKind == ast.CodeBlockKindFenced {
				line, _, _ := strings.Cut(answer[end:], "\n")
				end += len(line)
			}
			if lines := n.Value.Segments(); len(lines) > 0 {
				end = max(end, lines[len(lines)-1].Stop)
			}
			mark(start, end, plainKeep)
		case *ast.Link:
			if n.Reference == nil {
				keep(n.Destination)
			}
		case *ast.Image:
			if n.Reference == nil {
				keep(n.Destination)
			}
		case *ast.LinkReferenceDefinition:
			keep(n.Destination)
		case *ast.AutoLink:
			keep(n.Text)
		case *ast.CodeSpan:
			pos := n.Value.Index()
			if indices := n.Value.Indices(); len(indices) > 1 {
				pos.Stop = indices[len(indices)-1].Stop
			}
			if pos.Start < 1 || pos.Stop > len(answer) {
				break
			}
			start, end := pos.Start, pos.Stop
			for start > 0 && answer[start-1] == '`' {
				start--
			}
			for end < len(answer) && answer[end] == '`' {
				end++
			}
			content := strings.TrimSpace(answer[pos.Start:pos.Stop])
			if ids[content] || (strings.HasPrefix(content, "[[") && strings.HasSuffix(content, "]]") && len(content) >= 4 && ids[content[2:len(content)-2]]) {
				mark(start, end, plainOmit)
			} else {
				mark(start, end, plainKeep)
			}
		}
		return ast.WalkContinue, nil
	})
}

func markProtectedPlainCitations(line string, marks []byte, ids map[string]bool) {
	for start := 0; start < len(marks); {
		if marks[start] != plainKeep {
			start++
			continue
		}
		end := start + 1
		for end < len(marks) && marks[end] == plainKeep {
			end++
		}
		protected := make([]byte, end-start)
		if markPlainCitations(line[start:end], protected, ids) {
			for i, mark := range protected {
				if mark == plainOmit {
					marks[start+i] = mark
				}
			}
		}
		start = end
	}
}

func markPlainCitations(line string, marks []byte, ids map[string]bool) (changed bool) {
	markers := true
	for i := 0; i < len(line); {
		if marks[i] != 0 {
			changed = changed || marks[i] == plainOmit
			i++
			continue
		}
		if markers && strings.HasPrefix(line[i:], "[[") {
			close := strings.Index(line[i+2:], "]]")
			if close >= 0 {
				end := i + 2 + close
				if ids[line[i+2:end]] {
					for j := i; j < end+2; j++ {
						marks[j] = plainOmit
					}
					changed = true
				}
				i = end + 2
				continue
			}
			markers = false
		}
		r, width := utf8.DecodeRuneInString(line[i:])
		if plainWordBreak(r) {
			i += width
			continue
		}
		start := i
		for i += width; i < len(line) && marks[i] == 0; i += width {
			r, width = utf8.DecodeRuneInString(line[i:])
			if plainWordBreak(r) {
				break
			}
		}
		end := i
		if !ids[line[start:end]] {
			end = start + len(strings.TrimRight(line[start:end], ".:?"))
		}
		if ids[line[start:end]] {
			for j := start; j < end; j++ {
				marks[j] = plainOmit
			}
			changed = true
		}
	}
	return changed
}

func plainWordBreak(r rune) bool {
	// These characters occur inside identifiers and URLs.
	return !strings.ContainsRune("_.:-/?#@+%=&", r) &&
		(unicode.IsSpace(r) || unicode.IsPunct(r) || unicode.IsSymbol(r))
}

func appendPlainLine(out []byte, line string, marks []byte) []byte {
	indent := len(line) - len(strings.TrimLeft(line, " \t"))
	end := max(indent, len(strings.TrimRight(line, " \t\r")))
	out = append(out, line[:indent]...)
	start := len(out)
	gap := false
	for i := indent; i < end; i++ {
		switch {
		case marks[i] == plainOmit:
			continue
		case marks[i] == 0 && (line[i] == ' ' || line[i] == '\t'):
			gap = true
			continue
		case marks[i] == 0 && line[i] == ')' && len(out) > start && out[len(out)-1] == '(':
			out = out[:len(out)-1]
			gap = len(out) > start && out[len(out)-1] == ' '
			if gap {
				out = out[:len(out)-1]
			}
			continue
		}
		if gap && len(out) > start && (marks[i] == plainKeep || !strings.ContainsRune(".,;:!?)]", rune(line[i]))) {
			out = append(out, ' ')
		}
		gap = false
		out = append(out, line[i])
	}
	// Markdown uses trailing spaces to encode a hard break.
	return append(out, line[end:]...)
}

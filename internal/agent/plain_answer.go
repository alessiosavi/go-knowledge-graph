package agent

import (
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/alessiosavi/go-knowledge-graph/internal/productobs"
)

const plainSpanLimit = 160

// projectPlainAnswer cleans reader-facing Markdown. The stream uses the same
// lexer and spacing rules, keeping unfinished tokens between provider frames.
func projectPlainAnswer(text string) string {
	var p plainAnswerProjection
	return strings.TrimSpace(p.consume(text, true))
}

type plainAnswerProjection struct {
	pending    string
	indent     int // -1 after the first non-space byte on the source line
	fence      string
	longMarker bool
	gap        string
	parens     []string // spaces preceding '(' whose content is still empty
	lineText   bool
}

func (p *plainAnswerProjection) consume(text string, final bool) string {
	p.pending += text
	var out strings.Builder
	for p.pending != "" {
		if n, waiting := p.codeLine(final); waiting {
			break
		} else if n > 0 {
			p.writeParens(&out)
			out.WriteString(p.gap)
			p.gap = ""
			out.WriteString(p.pending[:n])
			p.advance(n)
			p.lineText = p.indent < 0
			continue
		}
		n, clean := p.token(final)
		if n == 0 {
			break
		}
		p.advance(n)
		p.writeToken(&out, clean)
	}
	if final {
		p.writeParens(&out)
	}
	return out.String()
}

func (p *plainAnswerProjection) advance(n int) {
	raw := p.pending[:n]
	p.pending = p.pending[n:]
	if last := strings.LastIndexByte(raw, '\n'); last >= 0 {
		p.indent = 0
		raw = raw[last+1:]
	}
	if p.indent >= 0 {
		if len(strings.Trim(raw, " ")) == 0 {
			p.indent += len(raw)
		} else {
			p.indent = -1
		}
	}
}

// codeLine detects fenced code at a Markdown line margin and copies its
// contents verbatim. Fence and content can arrive in different frames.
func (p *plainAnswerProjection) codeLine(final bool) (n int, waiting bool) {
	if p.longMarker {
		return 0, false
	}
	s := p.pending
	if p.fence == "" {
		if p.indent < 0 || p.indent > 3 {
			return 0, false
		}
		head := strings.TrimLeft(s[:min(len(s), 4-p.indent)], " ")
		if head == "" || head[0] != '`' && head[0] != '~' {
			return 0, false
		}
	}
	line, _, newline := strings.Cut(s, "\n")
	fence := ""
	if p.indent >= 0 && p.indent <= 3 {
		trimmed := strings.TrimLeft(line, " ")
		if len(line)-len(trimmed)+p.indent <= 3 && trimmed != "" && (trimmed[0] == '`' || trimmed[0] == '~') {
			n := len(trimmed) - len(strings.TrimLeft(trimmed, trimmed[:1]))
			if n == len(trimmed) && !newline && !final && n < 3 {
				return 0, true
			}
			if n >= 3 {
				fence = trimmed[:n]
				openingWithBacktick := p.fence == "" && fence[0] == '`' && strings.ContainsRune(trimmed[n:], '`')
				closingWithText := p.fence != "" && strings.TrimSpace(trimmed[n:]) != ""
				if openingWithBacktick || closingWithText {
					fence = ""
				}
			}
		}
	}
	if p.fence == "" && fence == "" {
		return 0, false
	}
	if !newline && !final && len(s) < plainSpanLimit && (p.fence == "" || strings.HasPrefix(fence, p.fence)) {
		return 0, true
	}
	if p.fence == "" {
		p.fence = fence
	} else if strings.HasPrefix(fence, p.fence) {
		p.fence = ""
	}
	if newline {
		return len(line) + 1, false
	}
	return len(line), false
}

var plainURL = regexp.MustCompile(`(?i)^(?:[a-z][a-z0-9+.-]*://|mailto:|(?:[a-z0-9_.-]+(?::[0-9]+)?)?/)`)

// token holds an unfinished word so bare IDs can be recognized across frames.
// For inline delimiters, stop buffering at the span limit even if no close
// has arrived. Overlong markers can then be discarded without buffering them.
func (p *plainAnswerProjection) token(final bool) (n int, clean string) {
	s := p.pending
	if p.longMarker || strings.HasPrefix(s, "[[") {
		start := 0
		if !p.longMarker {
			start = 2
		}
		if close := strings.Index(s[start:], "]]"); close >= 0 {
			p.longMarker = false
			return start + close + 2, ""
		}
		if final {
			if p.longMarker || len(s) >= plainSpanLimit {
				return len(s), ""
			}
			return start, s[:start]
		}
		if !p.longMarker && len(s) < plainSpanLimit {
			return 0, ""
		}
		p.longMarker = true
		if strings.HasSuffix(s, "]") {
			return len(s) - 1, ""
		}
		return len(s), ""
	}
	if s == "[" && !final {
		return 0, ""
	}
	if s[0] == '`' {
		return plainCodeSpan(s, final)
	}
	r, width := utf8.DecodeRuneInString(s)
	if plainWordBreak(r) {
		return width, s[:width]
	}
	url := plainURL.MatchString(s)
	end := strings.IndexFunc(s, func(r rune) bool {
		if url {
			return unicode.IsSpace(r) || strings.ContainsRune("<>\"`", r)
		}
		return plainWordBreak(r)
	})
	if end < 0 {
		if !final {
			return 0, ""
		}
		end = len(s)
	}
	word := s[:end]
	core := strings.TrimRight(word, ".:")
	if !url && plainInternalID(core) {
		return end, word[len(core):]
	}
	return end, word
}

func plainWordBreak(r rune) bool {
	return unicode.IsSpace(r) || strings.ContainsRune("()[]{}<>\"“”«»`,;!?*\\", r)
}

func plainCodeSpan(s string, final bool) (n int, clean string) {
	width := len(s) - len(strings.TrimLeft(s, "`"))
	end := len(s)
	if !final {
		end = min(end, plainSpanLimit)
	}
	for i := width; i < end; {
		next := strings.IndexByte(s[i:end], '`')
		if next < 0 {
			break
		}
		start := i + next
		i = start + len(s[start:]) - len(strings.TrimLeft(s[start:], "`"))
		if i-start == width && (i < len(s) || final) && i <= end {
			content := strings.TrimSpace(s[width:start])
			if plainInternalID(content) {
				return i, ""
			}
			if inner, ok := strings.CutPrefix(content, "[["); ok {
				if _, after, closed := strings.Cut(inner, "]]"); closed && after == "" {
					return i, ""
				}
			}
			return i, s[:i]
		}
	}
	if !final && len(s) < plainSpanLimit {
		return 0, ""
	}
	return width, s[:width]
}

func plainInternalID(text string) bool {
	if match := standaloneAnswerID.FindStringIndex(text); match != nil && match[0] == 0 && match[1] == len(text) {
		return true
	}
	if plainURL.MatchString(text) || strings.IndexFunc(text, unicode.IsSpace) >= 0 {
		return false
	}
	_, err := productobs.ProductStoreFromID(text)
	return err == nil
}

func (p *plainAnswerProjection) writeToken(out *strings.Builder, token string) {
	switch token {
	case "":
		return
	case "(":
		p.parens = append(p.parens, p.gap)
		p.gap = ""
		return
	case ")":
		if n := len(p.parens); n > 0 {
			p.gap = p.parens[n-1]
			p.parens = p.parens[:n-1]
			return
		}
	case "\n", "\r":
		p.writeParens(out)
		out.WriteString(p.gap)
		out.WriteString(token)
		p.gap, p.lineText = "", false
		return
	default:
		if r, _ := utf8.DecodeRuneInString(token); unicode.IsSpace(r) {
			p.gap += token
			return
		}
	}
	p.writeParens(out)
	p.writeGap(out, p.gap, token)
	p.gap = ""
	out.WriteString(token)
	p.lineText = true
}

func (p *plainAnswerProjection) writeParens(out *strings.Builder) {
	for _, gap := range p.parens {
		p.writeGap(out, gap, "(")
		out.WriteByte('(')
		p.lineText = true
	}
	p.parens = p.parens[:0]
}

func (p *plainAnswerProjection) writeGap(out *strings.Builder, gap, next string) {
	if gap == "" {
		return
	}
	if !p.lineText {
		out.WriteString(gap) // Preserve Markdown indentation.
	} else if !strings.ContainsRune(".,;:!?)]", rune(next[0])) {
		out.WriteByte(' ')
	}
}

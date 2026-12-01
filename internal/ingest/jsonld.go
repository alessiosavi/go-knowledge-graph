package ingest

import (
	"bytes"
	"encoding/json"
	"encoding/json/jsontext"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/alessiosavi/GoGPUtils/structdata"
)

const (
	jsonLDHeading         = "## Structured data"
	jsonLDMaxHeadingBytes = 60
	jsonLDMaxLineBytes    = 3500
	jsonLDMaxKeyBytes     = 256
	jsonLDTinyValueBytes  = 64
	jsonLDShortValueBytes = 512
	jsonLDMaxLines        = 500
	jsonLDMaxOutputBytes  = 128 << 10
)

// structuredData renders compact JSON values in the order provided by structdata.
func structuredData(body []byte) string {
	nodes, stats := structdata.Extract(body)
	var out strings.Builder
	seen := make(map[string]struct{}, len(nodes))
	lines, omittedLines, omittedNodes, omittedKeys := 0, 0, 0, 0
	for _, node := range nodes {
		identity := string(node.JSON())
		if _, ok := seen[identity]; ok {
			continue
		}
		seen[identity] = struct{}{}

		heading := structuredHeading(node.Types())
		prefix, prefixLines := heading+"\n", 1
		if out.Len() > 0 {
			prefix, prefixLines = "\n\n"+prefix, 2
		}
		wroteLine, omittedProperty := false, false
		appendLine := func(line string) {
			line = escapeHidden(line)
			if lines+prefixLines+1 > jsonLDMaxLines || out.Len()+len(prefix)+len(line) > jsonLDMaxOutputBytes {
				omittedLines++
				omittedProperty = true
				return
			}
			out.WriteString(prefix)
			out.WriteString(line)
			lines += prefixLines + 1
			prefix, prefixLines = "\n", 0
			wroteLine = true
		}
		for key, value := range node.Properties() {
			switch key {
			case "@context", "@graph", "image", "logo", "thumbnail", "thumbnailUrl", "contentUrl", "embedUrl":
				continue
			}
			skipped := renderStructuredProperty(key, value, appendLine)
			omittedKeys += skipped
			omittedProperty = omittedProperty || skipped > 0
		}
		if omittedProperty && !wroteLine {
			omittedNodes++
		}
	}
	if len(stats.Skipped) > 0 || omittedLines > 0 || omittedKeys > 0 {
		slog.Warn("ingest: JSON-LD omissions", "skipped", stats.Skipped, "omitted_lines", omittedLines,
			"omitted_nodes", omittedNodes, "omitted_keys", omittedKeys)
	}
	return out.String()
}

func structuredHeading(types []string) string {
	heading, separator := jsonLDHeading, ": "
	for _, label := range types {
		label = strings.Join(strings.FieldsFunc(label, func(r rune) bool {
			return unicode.IsSpace(r) || unicode.IsControl(r) || isHidden(r)
		}), " ")
		available := jsonLDMaxHeadingBytes - len(heading) - len(separator)
		if label == "" || available <= 0 {
			continue
		}
		end := utf8PrefixLen(label, available)
		if end == 0 {
			break
		}
		heading += separator + label[:end]
		if end < len(label) {
			break
		}
		separator = ", "
	}
	return strings.TrimSpace(heading)
}

func utf8PrefixLen(text string, limit int) int {
	end := min(limit, len(text))
	for end > 0 && end < len(text) && !utf8.RuneStart(text[end]) {
		end--
	}
	return end
}

// escapeHidden writes DEL, C1 and bidi control characters as JSON escapes. The
// section skips textclean, which removes them from visible text; an escape keeps
// the value. They can only occur inside the JSON strings of a line.
func escapeHidden(line string) string {
	if !strings.ContainsFunc(line, isHidden) {
		return line
	}
	var out strings.Builder
	for _, r := range line {
		if isHidden(r) {
			fmt.Fprintf(&out, "\\u%04x", r)
		} else {
			out.WriteRune(r)
		}
	}
	return out.String()
}

func isHidden(r rune) bool {
	return r >= 0x7f && r <= 0x9f || r >= 0x202a && r <= 0x202e || r >= 0x2066 && r <= 0x2069
}

func structuredLine(key string, value json.RawMessage) string {
	quoted, _ := jsontext.AppendQuote(nil, key) // structdata supplies valid UTF-8.
	return string(quoted) + ": " + string(value)
}

func renderStructuredProperty(key string, value json.RawMessage, emit func(string)) int {
	if len(key) > jsonLDMaxKeyBytes {
		return 1
	}
	line := structuredLine(key, value)
	if len(line) <= jsonLDMaxLineBytes {
		emit(line)
		return 0
	}
	switch value[0] {
	case '{':
		return renderStructuredObject(key, value, emit)
	case '[':
		// Decompose an array only when every element is an object.
		var items []json.RawMessage
		_ = json.Unmarshal(value, &items)
		if len(items) == 0 || slices.ContainsFunc(items, func(item json.RawMessage) bool {
			return item[0] != '{'
		}) {
			break
		}
		omitted := 0
		for i, item := range items {
			omitted += renderStructuredObject(key+"["+strconv.Itoa(i)+"]", item, emit)
		}
		return omitted
	}
	emit(line)
	return 0
}

func renderStructuredObject(key string, value json.RawMessage, emit func(string)) int {
	// The object is already compact and validated. Slice its encoded members
	// by decoder offset, preserving the original keys, values and duplicates.
	dec := jsontext.NewDecoder(bytes.NewReader(value), jsontext.AllowDuplicateNames(true))
	_, _ = dec.ReadToken() // {
	type member struct {
		name     string
		encoded  []byte
		value    json.RawMessage
		included bool
	}
	var members []member
	omitted := 0
	firstType := true
	for dec.PeekKind() == '"' {
		start := int(dec.InputOffset())
		if value[start] == ',' {
			start++
		}
		name, _ := dec.ReadToken()
		rawName := name.String()
		borrowed, _ := dec.ReadValue()
		end := int(dec.InputOffset())
		raw := value[end-len(borrowed) : end]
		if rawName == "@type" && firstType {
			firstType = false
			if isStructuredQuestion(raw) {
				emit(structuredLine(key, value))
				return 0
			}
		}
		if len(rawName) > jsonLDMaxKeyBytes {
			omitted++
			continue
		}
		members = append(members, member{name: rawName, encoded: value[start:end], value: raw})
	}

	line, _ := jsontext.AppendQuote(nil, key)
	line = append(line, ':', ' ', '{')
	prefixLen := len(line)
	include := func(m *member) {
		if len(line) > prefixLen {
			line = append(line, ',')
		}
		line = append(line, m.encoded...)
		m.included = true
	}
	// Reserve room for small qualifiers before considering medium-sized
	// members. If the small members alone overflow, split the line as text.
	for i := range members {
		m := &members[i]
		if len(m.value) <= jsonLDTinyValueBytes {
			include(m)
		}
	}
	for i := range members {
		m := &members[i]
		lineBytes := len(line) + len(m.encoded) + 1 // Closing brace.
		if len(line) > prefixLen {
			lineBytes++ // Comma.
		}
		if !m.included && len(m.value) <= jsonLDShortValueBytes && lineBytes <= jsonLDMaxLineBytes {
			include(m)
		}
	}
	emit(string(append(line, '}')))
	for _, m := range members {
		if !m.included {
			emit(structuredLine(key+"."+m.name, m.value))
		}
	}
	return omitted
}

func isStructuredQuestion(value json.RawMessage) bool {
	isQuestion := func(label string) bool {
		switch label {
		case "Question", "schema:Question", "http://schema.org/Question", "https://schema.org/Question":
			return true
		}
		return false
	}
	switch value[0] {
	case '"':
		var label string
		_ = json.Unmarshal(value, &label)
		return isQuestion(label)
	case '[':
		var types []string
		_ = json.Unmarshal(value, &types)
		return slices.ContainsFunc(types, isQuestion)
	}
	return false
}

// structuredStart returns the validated byte boundary, or the end of plain text.
func structuredStart(text string, tailBytes int) int {
	if tailBytes <= 0 || tailBytes > len(text) {
		return len(text)
	}
	start := len(text) - tailBytes
	if start != 0 && !strings.HasSuffix(text[:start], "\n\n") {
		return len(text)
	}
	heading, _, _ := strings.Cut(text[start:], "\n")
	if heading != jsonLDHeading && !strings.HasPrefix(heading, jsonLDHeading+": ") {
		return len(text)
	}
	return start
}

// structuredValueOffset skips the quoted key for sentence splitting. An
// older spool can still contain the original, non-JSON line format.
func structuredValueOffset(line string) int {
	if !strings.HasPrefix(line, `"`) {
		return 0
	}
	dec := jsontext.NewDecoder(strings.NewReader(line))
	if _, err := dec.ReadToken(); err != nil {
		return 0
	}
	offset := int(dec.InputOffset())
	if strings.HasPrefix(line[offset:], ": ") {
		return offset + 2
	}
	return 0
}

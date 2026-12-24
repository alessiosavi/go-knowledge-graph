package agent

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/alessiosavi/go-knowledge-graph/internal/answermarks"
	"github.com/alessiosavi/go-knowledge-graph/internal/chunkread"
	"github.com/alessiosavi/go-knowledge-graph/internal/graph"
	"github.com/yuin/goldmark/v2/util"
)

var errAskViewToolsUnsupported = errors.New("the AI provider does not accept tool calls, which this mode needs")

type askViewRun struct {
	events    askEvents
	evidence  []EvidenceItem
	documents map[string]string // chunk ID to document ID
	titles    map[string]string // document ID to title
}

func (s *Server) askDomainStores(ctx context.Context, domain string) ([]string, error) {
	if s.store == nil {
		return nil, errors.New("graph store is unavailable")
	}
	exists, stores, err := s.store.DomainStores(ctx, domain)
	switch {
	case ctx.Err() != nil:
		return nil, ctx.Err()
	case graph.IsQueryTimeout(ctx, err):
		return nil, context.DeadlineExceeded
	case errors.Is(err, context.Canceled):
		return nil, context.Canceled
	case err != nil:
		slog.WarnContext(ctx, "agent: domain stores lookup failed", "err", err)
		return nil, errors.New("could not read graph data for the agent")
	case !exists:
		return nil, nil
	default:
		return stores, nil
	}
}

func (s *Server) runAsk(ctx context.Context, req AskRequest, stores []string, events askEvents) (AskResponse, error) {
	if !s.cfg.Agent.AskView {
		return s.runWithEvents(ctx, req, events)
	}

	// Requests with validated product IDs already have the domain binding.
	if stores == nil && req.Domain != "" && s.store != nil {
		var err error
		stores, err = s.askDomainStores(ctx, req.Domain)
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
			return AskResponse{}, err
		}
		// After any other failure the structured run treats the missing bindings
		// as an empty list for this domain. An evaluation must not score that.
		if err != nil && evalObservation(ctx) != nil {
			return AskResponse{}, err
		}
	}
	view := askViewRun{
		events: events, evidence: make([]EvidenceItem, 0, s.maxSteps),
		documents: make(map[string]string), titles: make(map[string]string),
	}
	run, err := s.runStructuredAnswer(ctx, answerRequest{
		Question: req.Question, Domain: req.Domain, Generation: req.Generation, Context: req.context,
	}, stores, &responseRunState{
		instructions: req.instructions, instructionsMode: req.instructionsMode,
		maxToolCalls: s.cfg.Agent.ResponseToolCallLimit(),
	}, &view)
	if err != nil {
		return AskResponse{}, err
	}
	resp := answerResponse(view.render(run), view.evidence, run.Steps)
	if o := evalObservation(ctx); o != nil && resp.Answer == NoAnswerText {
		reason := outcomeNoAnswer
		if run.Outcome == outcomeFinalTurnFailed {
			reason = run.Outcome
		}
		o.Unanswered = string(reason)
	}
	return resp, nil
}

// modelToolResult removes display metadata before serializing or sizing a tool
// result. The original remains available for the text evidence.
func modelToolResult(result any) any {
	if chunks, ok := result.(chunkread.Result); ok {
		chunks.Chunks = slices.Clone(chunks.Chunks)
		for i := range chunks.Chunks {
			chunks.Chunks[i].DocumentTitle = ""
		}
		return chunks
	}
	return result
}

func (v *askViewRun) recordPassage(chunkID, docID, title string) {
	if docID == "" {
		return
	}
	v.documents[chunkID] = docID
	if title != "" {
		v.titles[docID] = title
	}
}

func (v *askViewRun) record(item EvidenceItem, result any) {
	switch out := result.(type) {
	case searchOut:
		for _, hit := range out.Hits {
			if hit.Kind == "chunk" {
				v.recordPassage(hit.ID, hit.DocumentID, hit.Title)
				for _, ref := range hit.SameText {
					v.recordPassage(ref.ID, ref.DocID, ref.Title)
				}
			}
		}
	case chunkread.Result:
		for _, chunk := range out.Chunks {
			v.recordPassage(chunk.ID, chunk.DocID, chunk.DocumentTitle)
		}
		// The same typed result already marshaled for the model. Titles are
		// strings, so adding them cannot introduce an encoding error.
		item.Result, _ = json.Marshal(out)
	}
	v.evidence = append(v.evidence, item)
}

func (v *askViewRun) recordTerm(evidence TermEvidence, round []chatMessage, passages chunkread.Result) error {
	if len(round) == 0 {
		return nil
	}
	passages.Chunks = slices.Clone(passages.Chunks)
	for i, passage := range evidence.Passages {
		passages.Chunks[i].DocumentTitle = passage.DocumentTitle
	}
	for i, call := range round[0].ToolCalls {
		tool, args := call.Function.Name, call.Function.Arguments
		item := EvidenceItem{
			Tool: tool, Arguments: rawOrNull([]byte(args)), Label: toolLabel(tool, args, false),
			Result: json.RawMessage(round[i+1].Content),
		}
		if v.events.tool != nil {
			if err := v.events.tool(streamEvent{Tool: tool, Arguments: item.Arguments, Label: item.Label, firstInStep: i == 0}); err != nil {
				return err
			}
		}
		var result any
		if tool == "get_chunks" {
			result = passages
		}
		v.record(item, result)
	}
	return nil
}

func (v *askViewRun) render(run answerRun) string {
	text, marks := run.Text, run.resolveMarks()
	if marks.json {
		return marks.summary(text)
	}
	evidenceIDs := plainAnswerIDs(v.evidence)
	if !strings.Contains(text, "[[") {
		return cleanSummaryExcept(text, nil, evidenceIDs)
	}
	literal := make([]byte, len(text))
	markPlainMarkdown(text, literal, evidenceIDs, true)
	edits := unresolvedAskMarkers(text, literal, marks.Spans)
	for _, span := range marks.Spans {
		edits = append(edits, askMarkerEdit{start: span[0], end: span[1]})
	}
	slices.SortFunc(edits, func(a, b askMarkerEdit) int { return cmp.Compare(a.start, b.start) })
	singleWord := false
	if len(marks.passages) != 0 {
		visible := make([]byte, 0, len(text))
		for i, next := 0, 0; i < len(text); i++ {
			for next < len(edits) && edits[next].end <= i {
				next++
			}
			cut := next < len(edits) && edits[next].label == "" && i >= edits[next].start
			if !cut && literal[i] != plainOmit {
				visible = append(visible, text[i])
			}
		}
		word := strings.TrimFunc(string(visible), func(r rune) bool { return !summaryWordRune(r) })
		singleWord = !strings.ContainsFunc(word, func(r rune) bool { return !summaryWordRune(r) })
	}

	var out strings.Builder
	var remove [][2]int
	emitted := make(map[string]bool)
	pending := marks.passages
	hasReferenceDefinition := strings.Contains(text, "]:")
	last := 0
	for _, edit := range edits {
		for len(pending) > 0 && pending[0].start < edit.start {
			pending = pending[1:]
		}
		if literal[edit.start] == plainOmit {
			continue // answerResponse removes the entire citation-only code span.
		}
		out.WriteString(text[last:edit.start])
		last = edit.end
		start := out.Len()
		out.WriteString(edit.label)
		bindsNext := last < len(text) && strings.ContainsRune(":([", rune(text[last]))
		for len(pending) > 0 && pending[0].start == edit.start {
			doc := v.documents[pending[0].chunkID]
			pending = pending[1:]
			title := strings.TrimSpace(v.titles[doc])
			if title == "" || emitted[doc] || literal[edit.start] == plainKeep || singleWord {
				continue
			}
			if prev, _ := utf8.DecodeLastRuneInString(out.String()); out.Len() != 0 && !unicode.IsSpace(prev) {
				out.WriteByte(' ')
			}
			writeAskTitle(&out, title, hasReferenceDefinition || bindsNext)
			emitted[doc] = true
		}
		if start == out.Len() {
			// Retain the gap for the shared marker spacing and ID cleanup.
			if n := len(remove); n == 0 || remove[n-1][0] != start {
				remove = append(remove, [2]int{start, start})
			}
			if start > 0 && out.String()[start-1] == ' ' && last < len(text) && text[last] == ' ' {
				last++
			}
		}
	}
	out.WriteString(text[last:])
	return cleanSummaryExcept(out.String(), remove, evidenceIDs)
}

type askMarkerEdit struct {
	start, end int
	label      string
}

var (
	// One token: a graph or chunk ID or a prefix of one, a product ID (host:id),
	// each with or without a label before it, or a lowercase "label:value".
	askIDToken = regexp.MustCompile(`^(?:(?i:(?:[\w-]+:)*(?:[[:xdigit:]]{12}|[a-z0-9-]+(?:\.[a-z0-9-]+)+:))\S*|[a-z][a-z0-9-]*:[^\s/]\S*)$`)
	// A marker may start with a sign followed by an ID label.
	askMarkerSign = regexp.MustCompile(`(?i)^(?:` + answermarks.AlternativePrefix + `|` + answermarks.PastPrefix + `|\?)\s*`)
	askNamedID    = regexp.MustCompile(`(?i)^(?:product|chunk|passage|graph|document)[ _]id\s*:`)
	// Field and tool names carry no digits; a lowercase product code usually does.
	askFieldToken = regexp.MustCompile(`^[a-z_-]*$`)
)

// unresolvedAskMarkers finds citation debris left by the structured resolver,
// for text asks and output_text. It touches only what looks like a citation:
// readable labels, arrays, table cells, escapes and Markdown literals stay.
func unresolvedAskMarkers(text string, literal []byte, resolved [][2]int) []askMarkerEdit {
	isID := func(token string) bool { return token == "" || askIDToken.MatchString(token) }
	var edits []askMarkerEdit
	for i, pos := 0, 0; pos < len(text); {
		limit := len(text)
		if i < len(resolved) {
			limit = resolved[i][0]
			if pos == limit {
				pos = resolved[i][1]
				i++
				continue
			}
		}
		open := strings.Index(text[pos:limit], "[[")
		if open < 0 {
			pos = limit
			continue
		}
		start := pos + open
		pos = start + 2
		if literal[start] != 0 || start > 0 && text[start-1] == '\\' || strings.HasPrefix(text[pos:limit], "[") {
			continue
		}
		rest := text[pos:limit]
		end := 0
		for end < len(rest) && rest[end] != '\r' && rest[end] != '\n' &&
			!strings.HasPrefix(rest[end:], "[[") && !strings.HasPrefix(rest[end:], "]]") {
			end++
		}
		tail := rest[:end]
		edit := askMarkerEdit{start: start, end: pos}
		switch {
		case strings.HasPrefix(rest[end:], "]]"):
			edit.end += end + 2
			if strings.TrimSpace(tail) != "" && json.Valid([]byte(text[start:edit.end])) {
				continue // An array, not a citation.
			}
			var labels []string
			for part := range strings.FieldsFuncSeq(tail, func(r rune) bool { return r == '|' || r == ',' }) {
				// Models sometimes nest single brackets inside a group.
				part = askMarkerSign.ReplaceAllString(strings.Trim(part, "[] \t"), "")
				if name, id, ok := strings.Cut(part, ": "); ok && !askNamedID.MatchString(part) && isID(strings.TrimSpace(id)) {
					part = name // "Lamp A: <id>"
				}
				if !isID(part) && !askNamedID.MatchString(part) && !askFieldToken.MatchString(part) {
					labels = append(labels, part)
				}
			}
			if len(labels) > 1 && strings.Contains(tail, "|") {
				before := text[strings.LastIndexByte(text[:start], '\n')+1 : start]
				after, _, _ := strings.Cut(text[edit.end:], "\n")
				if strings.Contains(before, "|") || strings.Contains(after, "|") {
					continue // The bar inside separates table cells, not names.
				}
			}
			edit.label = strings.Join(labels, ", ")
		default:
			end := strings.IndexFunc(tail, func(r rune) bool { return r == ']' || r == ',' || r == '[' || unicode.IsSpace(r) })
			if end < 0 {
				end = len(tail)
			}
			if isID(tail[:end]) {
				edit.end += end
			}
			// Stray brackets and separators from truncated citation lists.
			rest := text[edit.end:limit]
			switch {
			case strings.HasPrefix(rest, "[]"):
				edit.end += len("[]")
			case strings.HasPrefix(rest, "]"):
				edit.end++
			}
			rest = text[edit.end:limit]
			if strings.HasPrefix(rest, ",]") {
				edit.end += len(",]")
			} else if strings.HasPrefix(rest, ",") {
				next := strings.TrimLeft(rest[1:], " \t")
				if strings.HasPrefix(next, "[[") || strings.HasPrefix(next, ".") {
					edit.end++
				}
			}
		}
		if !slices.ContainsFunc(literal[start:edit.end], func(b byte) bool { return b != 0 }) {
			edits = append(edits, edit)
			pos = edit.end
		}
	}
	return edits
}

var askTitleEntity = regexp.MustCompile(`^&(?:[a-zA-Z][a-zA-Z0-9]*|#[0-9]{1,7}|#[xX][[:xdigit:]]{1,6});`)

func writeAskTitle(out *strings.Builder, title string, escapeOpening bool) {
	if escapeOpening {
		out.WriteByte('\\')
	}
	out.WriteByte('[')
	alphanumeric := func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }
	var prev rune
	for i, r := range title {
		switch {
		case strings.ContainsRune("\\`*[]<~|", r):
			out.WriteByte('\\')
		case r == '_':
			next, _ := utf8.DecodeRuneInString(title[i+1:])
			if !alphanumeric(prev) || !alphanumeric(next) {
				out.WriteByte('\\')
			}
		case r == '&':
			if entity := askTitleEntity.FindString(title[i:]); entity != "" {
				_, named := util.LookUpHTML5EntityByName(entity[1 : len(entity)-1])
				if named || entity[1] == '#' {
					out.WriteByte('\\')
				}
			}
		case r == '\r' || r == '\n':
			r = ' '
		}
		out.WriteRune(r)
		prev = r
	}
	out.WriteByte(']')
}

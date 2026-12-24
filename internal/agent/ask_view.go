package agent

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/alessiosavi/go-knowledge-graph/internal/chunkread"
	"github.com/alessiosavi/go-knowledge-graph/internal/graph"
)

var errAskViewToolsUnsupported = errors.New("the AI provider does not accept tool calls, which this mode needs")

type askViewRun struct {
	events    askEvents
	evidence  []EvidenceItem
	documents map[string]string // chunk ID to document ID
	titles    map[string]string // document ID to title
}

func (s *Server) runAsk(ctx context.Context, req AskRequest, events askEvents) (AskResponse, error) {
	if !s.cfg.Agent.AskView {
		return s.runWithEvents(ctx, req, events)
	}

	var stores []string
	if req.Domain != "" && s.store != nil {
		exists, domainStores, err := s.store.DomainStores(ctx, req.Domain)
		switch {
		case ctx.Err() != nil:
			return AskResponse{}, ctx.Err()
		case graph.IsQueryTimeout(ctx, err):
			return AskResponse{}, context.DeadlineExceeded
		case errors.Is(err, context.Canceled):
			return AskResponse{}, context.Canceled
		case err != nil:
			slog.WarnContext(ctx, "agent: domain stores lookup failed", "err", err)
			return AskResponse{}, errors.New("could not read graph data for the agent")
		case exists:
			stores = domainStores
		}
	}
	view := askViewRun{
		events: events, evidence: make([]EvidenceItem, 0, s.maxSteps),
		documents: make(map[string]string), titles: make(map[string]string),
	}
	run, err := s.runStructuredAnswer(ctx, AnswerRequest{
		Question: req.Question, Domain: req.Domain, Generation: req.Generation,
	}, stores, &responseRunState{
		instructions: req.instructions, instructionsMode: req.instructionsMode,
		maxToolCalls: s.cfg.Agent.ResponseToolCallLimit(),
	}, &view)
	if err != nil {
		return AskResponse{}, err
	}
	return answerResponse(view.render(run), view.evidence, run.Steps), nil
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
	text, marks := run.Text, run.resolveMarks(true)
	if marks.json {
		return marks.summary(text)
	}
	evidenceIDs := plainAnswerIDs(v.evidence)
	var pending []passageMarker
	var literal []byte
	if len(marks.passages) != 0 {
		withoutMarks, _ := cutSummarySpans(text, marks.Spans)
		word := strings.TrimFunc(withoutMarks, func(r rune) bool { return !summaryWordRune(r) })
		if strings.ContainsFunc(word, func(r rune) bool { return !summaryWordRune(r) }) {
			pending = marks.passages
			literal = make([]byte, len(text))
			markPlainMarkdown(text, literal, nil)
		}
	}

	var out strings.Builder
	var remove [][2]int
	emitted := make(map[string]bool)
	last := 0
	for _, span := range marks.Spans {
		out.WriteString(text[last:span[0]])
		last = span[1]
		start := out.Len()
		for len(pending) > 0 && pending[0].start == span[0] {
			doc := v.documents[pending[0].chunkID]
			pending = pending[1:]
			title := strings.TrimSpace(v.titles[doc])
			if title == "" || emitted[doc] || literal[span[0]] == plainKeep {
				continue
			}
			if prev, _ := utf8.DecodeLastRuneInString(out.String()); out.Len() != 0 && !unicode.IsSpace(prev) {
				out.WriteByte(' ')
			}
			out.WriteByte('[')
			for _, r := range title {
				if r == '\r' || r == '\n' {
					r = ' '
				}
				if strings.ContainsRune("\\`*_{}[]<>()#+-.!|~&$", r) {
					out.WriteByte('\\')
				}
				out.WriteRune(r)
			}
			out.WriteByte(']')
			emitted[doc] = true
		}
		if start == out.Len() {
			// Retain the gap for the shared marker spacing and ID cleanup.
			remove = append(remove, [2]int{start, start})
			if start > 0 && out.String()[start-1] == ' ' && last < len(text) && text[last] == ' ' {
				last++
			}
		}
	}
	out.WriteString(text[last:])
	return cleanSummaryExcept(out.String(), remove, evidenceIDs)
}

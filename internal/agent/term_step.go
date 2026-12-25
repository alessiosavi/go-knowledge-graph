package agent

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"time"
	"unicode/utf8"

	"github.com/alessiosavi/go-knowledge-graph/internal/chunkread"
	"github.com/alessiosavi/go-knowledge-graph/internal/graph"
	"github.com/alessiosavi/go-knowledge-graph/internal/obs"
	"github.com/alessiosavi/go-knowledge-graph/internal/vocabulary"
)

type termTurn struct {
	outcome  Outcome
	store    string
	reading  *vocabulary.Reading
	passages chunkread.Result
	askCards graph.ProductCards
	askDocs  map[string]graph.ChunkDocument
	// An open counts when its complete result was part of the request that
	// produced the final reply.
	openAt          map[string]int
	visibleMessages int
}

func (s *Server) applyResponseTerm(ctx context.Context, question, domain string, answer *answerLoopState, req *chatRequest, prompt *responsePrompt) error {
	active, ok := s.vocabulary.active[domain]
	if !ok {
		return nil
	}
	d := active.Match(question, responseTermHistory(answer, *prompt))
	log := obs.AgentTerm{Outcome: string(d.Outcome), PickSource: d.PickSource, Reason: d.Reason}
	defer func() { obs.AgentAsk(ctx).Term(log) }()
	if d.Outcome == vocabulary.None {
		return nil
	}
	log.TermID = d.Term.ID
	if d.Reading != nil {
		log.ReadingID = d.Reading.ID
	}
	if len(answer.stores) != 1 || answer.stores[0] != active.Scope.Store {
		log.Outcome, log.Reason = string(vocabulary.None), "vocabulary_evidence_missing"
		if len(answer.stores) > 1 {
			log.Reason = "multi_store"
		}
		return nil
	}

	remaining := s.timeout
	if deadline, ok := ctx.Deadline(); ok {
		remaining = time.Until(deadline)
	}
	deadline, reserve := s.cfg.Term.ReadLimits()
	budget := TermBudget(remaining, deadline, reserve)
	evidence := TermEvidence{Reason: "term_budget_exhausted"}
	outcome := TermRetrievalFailed
	var askCards graph.ProductCards
	if budget > 0 {
		reader, err := s.TermReader()
		if err != nil {
			evidence.Reason = "term_reader_unavailable"
		} else {
			evidence, outcome, err = readTerm(ctx, reader, active.Scope, d, question, budget, func(readCtx context.Context) error {
				// Preserve the watermark and any aliases this saved turn records.
				var requested []string
				if c := answer.responses.conversation; c != nil && c.save {
					requested = responseRequestedProducts(c, answer.conversation)
				}
				cards, err := s.store.ProductCards(readCtx, domain, requested, 0)
				askCards = cards
				return err
			})
			if err != nil {
				evidence.Reason = "term_read_failed"
				if errors.Is(err, context.DeadlineExceeded) {
					evidence.Reason = "term_deadline"
				}
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	log.Outcome, log.Query, log.EligibleIDs, log.Reason = string(outcome), evidence.Query, evidence.EligibleIDs, evidence.Reason
	if outcome == vocabulary.None {
		return nil
	}
	if !termPassagesValid(evidence) {
		log.Outcome, log.Reason = string(vocabulary.None), "vocabulary_evidence_missing"
		return nil
	}

	term := &termTurn{outcome: outcome, store: active.Scope.Store, reading: d.Reading, askCards: askCards}
	if outcome == vocabulary.Ask {
		term.askDocs = make(map[string]graph.ChunkDocument, len(evidence.Passages))
		for _, p := range evidence.Passages {
			term.askDocs[p.ID] = graph.ChunkDocument{
				DocumentID: p.DocumentID, Title: p.DocumentTitle, Source: p.Source, SourceKind: p.SourceKind, Domain: domain,
				DocumentDate: p.DocumentDate, DocumentDateSource: p.DocumentDateSource,
			}
		}
	}
	round, err := term.evidenceRound(evidence, s.llm.syntheticToolCall)
	if err != nil {
		return err
	}
	applied := *prompt
	applied.appendTermRule(termRule(term.verifiedDecision(d), outcome))
	candidate := *req
	candidate.Messages = append(slices.Clone(applied.messages), round...)
	// Both shapes and any later model rounds use the same estimate, even
	// if an unrelated response updates calibration while this turn runs.
	candidate.termInputBytes = s.responseInputBytes()
	shapes := []chatRequest{applied.finalRequest(candidate)}
	if outcome == TermRetrievalFailed {
		// The fallback goes directly to the shared tools-less final turn.
		candidate.Tools, candidate.ToolChoice = nil, ""
	} else {
		shapes = append(shapes, applied.withEventRule(candidate))
	}
	for _, shape := range shapes {
		if err := s.responsePreflight(shape); err != nil {
			if errors.Is(err, errResponseTokenBudget) {
				log.Outcome, log.Reason = string(vocabulary.None), "term_evidence_too_large"
				return nil
			}
			return err
		}
	}
	if len(round) != 0 && len(req.Tools) == 0 {
		log.Outcome, log.Reason = string(vocabulary.None), "term_evidence_too_large"
		return nil
	}
	*prompt, *req = applied, candidate
	answer.term = term
	// Replay fitting and pruning have finished. The newly appended round is
	// outside the list of removable model rounds.
	term.recordEvidence(ctx, s, answer.Seen, round, len(applied.messages))
	if answer.view != nil {
		if err := answer.view.recordTerm(evidence, round, term.passages); err != nil {
			return err
		}
	}
	if outcome == vocabulary.Resolved {
		log.InjectedIDs = evidence.EligibleIDs
	}
	return nil
}

func (t *termTurn) evidenceRound(evidence TermEvidence, newToolCall func(id, name, arguments string) toolCall) ([]chatMessage, error) {
	if t.outcome == TermRetrievalFailed || len(evidence.Passages) == 0 {
		return nil, nil
	}
	t.passages.Meta = chunkread.Meta{Missing: []string{}, Truncated: []string{}, OmittedForBudget: []string{}}
	ids := make([]string, 0, len(evidence.Passages))
	for _, p := range evidence.Passages {
		t.passages.Chunks = append(t.passages.Chunks, chunkread.Item{ID: p.ID, DocID: p.DocumentID, Seq: p.Seq, Text: string(p.Text)})
		ids = append(ids, p.ID)
	}
	t.passages.Meta.Returned = len(ids)

	assistant := chatMessage{Role: "assistant"}
	round := make([]chatMessage, 1, 2+len(evidence.Eligible))
	add := func(tool string, args any, raw []byte) error {
		arguments, err := json.Marshal(args)
		if err != nil {
			return err
		}
		call := newToolCall("gkg_term_"+strconv.Itoa(len(round)), tool, string(arguments))
		assistant.ToolCalls = append(assistant.ToolCalls, call)
		round = append(round, chatMessage{Role: "tool", ToolCallID: call.ID, Content: string(raw)})
		return nil
	}
	passages, err := json.Marshal(t.passages)
	if err != nil {
		return nil, err
	}
	if err := add("get_chunks", map[string]any{"ids": ids, "with_products": false}, passages); err != nil {
		return nil, err
	}
	for _, product := range evidence.Eligible {
		if err := add("get_product", map[string]any{"id": product.CanonicalID, "with_mentions": false, "with_texts": true}, product.Payload); err != nil {
			return nil, err
		}
	}
	round[0] = assistant
	return round, nil
}

func (t *termTurn) verifiedDecision(d vocabulary.Decision) vocabulary.Decision {
	verified := make(map[string]bool, len(t.passages.Chunks))
	for _, p := range t.passages.Chunks {
		verified[p.ID] = true
	}
	filter := func(reading vocabulary.Reading) vocabulary.Reading {
		reading.Passages = slices.DeleteFunc(slices.Clone(reading.Passages), func(p vocabulary.PassageRef) bool { return !verified[p.ID] })
		return reading
	}
	if d.Reading != nil {
		reading := filter(*d.Reading)
		d.Reading = &reading
	}
	if d.Outcome == vocabulary.Ask {
		term := *d.Term
		term.Readings = slices.Clone(term.Readings)
		for i, reading := range term.Readings {
			term.Readings[i] = filter(reading)
		}
		d.Term = &term
	}
	return d
}

func (t *termTurn) recordEvidence(ctx context.Context, s *Server, seen *seenIndex, round []chatMessage, offset int) {
	if len(round) == 0 {
		return
	}
	seen.record("get_chunks", t.passages)
	if t.outcome == vocabulary.Resolved {
		t.openAt = make(map[string]int)
	}
	for i, call := range round[0].ToolCalls {
		result := round[i+1].Content
		if call.Function.Name == "get_product" {
			var out productDetailOut
			if json.Unmarshal([]byte(result), &out) == nil {
				seen.record("get_product", out)
				t.recordOpen(out.ProductID, offset+i+1)
			}
		}
		if evalObservation(ctx) != nil {
			s.observeEvalEvidence(ctx, EvidenceItem{Tool: call.Function.Name, Arguments: json.RawMessage(call.Function.Arguments),
				Result: json.RawMessage(result)}, result)
		}
	}
}

func (t *termTurn) recordOpen(productID string, index int) {
	if t == nil || t.openAt == nil || productID == "" {
		return
	}
	if _, ok := t.openAt[productID]; !ok {
		t.openAt[productID] = index
	}
}

func (t *termTurn) opened(id string) bool {
	index, ok := t.openAt[id]
	return ok && index < t.visibleMessages
}

func termPassagesValid(evidence TermEvidence) bool {
	return !slices.ContainsFunc(evidence.Passages, func(p vocabulary.Passage) bool { return !utf8.Valid(p.Text) })
}

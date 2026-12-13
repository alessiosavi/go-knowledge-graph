package agent

import (
	"context"
	"encoding/json"
	"log/slog"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"github.com/alessiosavi/go-knowledge-graph/internal/graph"
	"github.com/alessiosavi/go-knowledge-graph/internal/obs"
	"github.com/alessiosavi/go-knowledge-graph/internal/search"
)

// Evidence instructions are independent of tone, caller presentation, and
// the tool schema. The same final turn selects evidence in both modes.
const evidencePolicy = `- Preserve competing interpretations. Search for the expression itself. Similarity and co-occurrence are leads only. Open suggested products and require independent context. Use every supporting edge for a chain.
- For terminology, ambiguous names, technical attributes or chains, return private JSON {"evidence_sections":[{"kind":"excerpt","sources":["chunk id"]}],"clarify":false,"language":"en"}. Use kind identity with product, attribute with product, field, exact value including unit and optional variant, agreement with independent sources and identical value, or chain with ordered sources (reverse_second=true for edges sharing a target). Include only permitted details. Keep ordinary presentation rules for other answers.
`

// Plain affirmative formatting requests only. A passing mention of JSON,
// including a prohibition, must not switch the renderer.
var requestJSON = regexp.MustCompile(`(?i)(?:^|[.!?\n])\s*(?:please\s+)?(?:(?:use|return|output|(?:respond|answer)\s+(?:in|with)|format as)\s+|format\s*:\s*)?(?:only\s+)?(?:an?\s+)?json\b`)

type assertion struct {
	Kind, Product, Field, Value, Variant string
	ReverseSecond                        bool `json:"reverse_second,omitempty"`
	Sources                              []string
}
type proposal struct {
	Sections []assertion `json:"evidence_sections"`
	Clarify  bool
	Language string
}
type supportState string

const (
	candidate    supportState = "candidate"
	supported    supportState = "supported"
	corroborated supportState = "corroborated"
	conflicting  supportState = "conflicting"
	unresolved   supportState = "unresolved"
)

type interpretation struct {
	subject  string
	passages []string
	product  string
	state    supportState
}
type decision struct {
	text string
	interpretation
}

type visibleTool struct {
	name   string
	result any
}

// A response budget can remove complete rounds after tools have finished.
// Defer all indexing until the final visible prefix is known.
func (e *requestEvidence) commitVisible() {
	failedSearch := false
	for _, item := range e.visible {
		if item.result != nil {
			e.seen.record(item.name, item.result)
		} else if item.name == "search" || item.name == "find_products" {
			failedSearch = true
		}
	}
	if failedSearch && !e.seen.covered && len(e.seen.products) > 0 {
		e.seen.incomplete = true
	}
	e.visible = nil
}
func (e *requestEvidence) retain(messages []chatMessage) {
	n := 0
	for _, m := range messages {
		if m.Role == "tool" {
			n++
		}
	}
	e.visible = e.visible[:min(n, len(e.visible))]
}
func terms(s string) []string { return graph.ProductSearchTokens(graph.FoldProductSearchText(s)) }
func containsWords(text, query []string) bool {
	if len(query) == 0 || len(query) > len(text) {
		return false
	}
	for i := 0; i+len(query) <= len(text); i++ {
		if slices.Equal(text[i:i+len(query)], query) {
			return true
		}
	}
	return false
}

func (s *seenIndex) evidenceHit(h searchHitOut) {
	switch h.Kind {
	case "product":
		if h.ProductID == "" {
			return
		}
		if h.Match == "name" || h.Match == "meaning" {
			s.risky = true
		}
		if h.Match == "code" && h.NameSpan != "" && containsWords(s.question, terms(h.NameSpan)) {
			s.exact[h.ProductID] = true
		}
	case "chunk":
		if h.Snippet == nil || h.DocumentID == "" {
			return
		}
		prior, exists := s.sources[h.ID]
		if exists {
			// Keep the actual cited version. Another window of the same
			// chunk cannot inherit a proof that was outside that window.
			if prior.DocumentID != h.DocumentID || slices.Contains(s.direct, h.ID) || prior.Provenance != nil {
				return
			}
		}
		if len(s.constraint.expression) > 0 {
			if quote := s.constraint.excerpt(*h.Snippet); quote != "" {
				h.Snippet = &quote
				s.direct = append(s.direct, h.ID)
			}
			s.sources[h.ID] = h
			return
		}
		s.sources[h.ID] = h
		// A pronoun can refer to one revalidated card. Require its entire
		// current title and additional visible text, even for short model
		// suffixes that a partial expression match would ignore.
		if search.DirectContext(*h.Snippet, s.question) || s.referenceContext(*h.Snippet) {
			s.direct = append(s.direct, h.ID)
		}
	}
}

func (s *seenIndex) referenceContext(snippet string) bool {
	if len(s.referenceTitle) == 0 {
		return false
	}
	words := terms(snippet)
	return len(words) > len(s.referenceTitle) && containsWords(words, s.referenceTitle)
}

func (s *seenIndex) verify(a assertion) decision {
	d := decision{interpretation: interpretation{subject: a.Field, passages: a.Sources, state: unresolved}}
	switch a.Kind {
	case "excerpt", "agreement", "chain":
		if len(a.Sources) == 0 || len(a.Sources) > maxAnswerCitations {
			return d
		}
		var quotes []string
		docs := map[string]bool{}
		for _, id := range a.Sources {
			h, ok := s.sources[id]
			if !ok || h.Snippet == nil || h.DocumentID == "" {
				return d
			}
			if a.Kind == "excerpt" && !slices.Contains(s.direct, id) {
				return d
			}
			if a.Kind == "agreement" && (a.Value == "" || *h.Snippet != a.Value || !slices.Contains(s.direct, id)) {
				return d
			}
			docs[h.DocumentID] = true
			quotes = append(quotes, *h.Snippet)
		}
		if a.Kind == "agreement" && len(docs) < 2 {
			return d
		}
		if a.Kind == "chain" && !s.connected(a.Sources, a.ReverseSecond) {
			return d
		}
		d.text = strings.Join(quotes, "\n\n")
		d.state = supported
		if a.Kind == "agreement" {
			d.state = corroborated
		}
	case "attribute", "identity":
		id, ok := s.Product(a.Product)
		if _, pending := s.pending[a.Product]; pending {
			d.state = candidate
			return d
		}
		if !ok || !s.covered || s.incomplete {
			return d
		}
		p, opened := s.opened[id]
		if !opened || p.Title == "" {
			return d
		}
		title := terms(p.Title)
		identified := s.exact[id] || s.confirmedNames[id] || s.reference == id
		if len(s.constraint.expression) > 0 {
			identified = s.constraint.matchesProduct(p, a)
			if !identified {
				return d
			}
		}
		if !identified && !containsWords(s.question, title) {
			return d
		}
		d.product = id
		d.subject = p.Title
		if a.Kind == "identity" {
			// A title containing just one term of a technical expression
			// does not connect the expression to that product.
			if !identified && len(title) == 1 && !slices.Equal(s.question, title) && !s.supportsName(title[0], p.Product) {
				return d
			}
			d.text = p.Title
			d.state = supported
			return d
		}
		if a.Field == "" || a.Value == "" || p.SelectedVariant != a.Variant {
			return d
		}
		if a.Variant != "" && !slices.ContainsFunc(p.Variants, func(v graph.ProductVariant) bool {
			return v.ProductID == a.Variant && (containsWords(s.question, terms(v.SKU)) || containsWords(s.question, terms(v.Title)))
		}) {
			return d
		}
		// The model can map a paraphrase to a field. Show the literal
		// catalogue predicate and value so no inferred property is asserted.
		// A competing one-word title still needs contextual support.
		if !identified && len(title) == 1 && !containsWords(s.question, terms(a.Field)) && !s.supportsName(title[0], p.Product) && len(s.direct) > 0 {
			return d
		}
		found := false
		for _, f := range p.Features {
			if !slices.Contains([]string{f.Feature.ID, f.Feature.Name, f.Feature.Key}, a.Field) {
				continue
			}
			if f.Conflict || f.ReleaseID == "" || f.Raw != a.Value {
				d.state = conflicting
				return d
			}
			found = true
		}
		if found {
			d.text = p.Title + " — " + a.Field + " " + a.Value + " (catalogue only)"
			d.state = supported
		}
	}
	return d
}

func (s *seenIndex) connected(ids []string, reverseSecond bool) bool {
	if len(ids) != 2 || ids[0] == ids[1] {
		return false
	}
	first, second := s.sources[ids[0]], s.sources[ids[1]]
	if first.Provenance == nil || second.Provenance == nil || first.Domain == nil || second.Domain == nil || *first.Domain != *second.Domain {
		return false
	}
	for _, a := range first.Provenance.Relations {
		for _, b := range second.Provenance.Relations {
			if a.Continues(b, reverseSecond) {
				return true
			}
		}
	}
	return false
}

// Legacy marker answers can also contain specifications. Keep the
// numerical token and its unit together and check a visible released
// value on the named product or an actual excerpt, including case.
var specification = regexp.MustCompile(`\b[0-9]+(?:[.,][0-9]+)?(?:\s*[:/]\s*[0-9]+|\s*[%°µμ]|\s*[\pL]{1,6}\b)`)
var draftMarker = regexp.MustCompile(`https?://\S+|\[\[[^\]\n]+\]\]`)

func (s *seenIndex) unsupportedSpec(draft string) bool {
	plain := draftMarker.ReplaceAllString(draft, "")
	for _, span := range specification.FindAllStringIndex(plain, -1) {
		value := plain[span[0]:span[1]]
		matched, ambiguous := false, false
		closest := -1
		var owner string
		eligible := true
		for _, p := range s.opened {
			if p.Title == "" {
				continue
			}
			pos := strings.LastIndex(strings.ToLower(plain[:span[0]]), strings.ToLower(p.Title))
			if pos < 0 || pos < closest {
				continue
			}
			if pos == closest {
				if len(p.Title) < len(owner) {
					continue
				}
				if len(p.Title) == len(owner) {
					ambiguous = true
					continue
				}
			}
			ambiguous = false
			closest = pos
			owner = p.Title
			eligible = p.SelectedVariant == ""
			matched = false
			for _, f := range p.Features {
				if !f.Conflict && f.ReleaseID != "" && f.Raw == value && p.SelectedVariant == "" {
					matched = true
				}
			}
		}
		if ambiguous {
			return true
		}
		if !matched && eligible {
			for _, excerpts := range s.excerpts {
				for _, ex := range excerpts {
					if supportsSpecification(ex.Text, owner, value) {
						matched = true
						break
					}
				}
				if matched {
					break
				}
			}
		}
		if !matched {
			return true
		}
	}
	return false
}

// Legacy prose has no typed subject. Accept only a bare title or an
// explicit measurement predicate, so "the X adapter" cannot certify X.
var measurementPredicate = regexp.MustCompile(`^(?:(?:has|is|measures|weighs)(?: an?(?: \pL+ of)?)?|(?:ha|e|è|misura|pesa)(?: un[ao]?(?: \pL+ di)?)?)$`)

func measurementSubject(clause, name []string, previous bool) bool {
	if len(clause) == 0 || len(name) == 0 {
		return false
	}
	if slices.Contains([]string{"and", "ed", "e"}, clause[0]) {
		clause = clause[1:]
		if previous && measurementPredicate.MatchString(strings.Join(clause, " ")) {
			return true
		}
	}
	if len(clause) > 0 && clause[0] != name[0] && slices.Contains([]string{"the", "il", "lo", "la", "l"}, clause[0]) {
		clause = clause[1:]
	}
	if len(clause) < len(name) || !slices.Equal(clause[:len(name)], name) {
		return false
	}
	return len(clause) == len(name) || measurementPredicate.MatchString(strings.Join(clause[len(name):], " "))
}

// Bind each quantity to the subject of its own clause, including in
// comparisons and longer lists of measurements.
func supportsSpecification(text, title, value string) bool {
	name := terms(title)
	start, bound := 0, false
	for _, loc := range specification.FindAllStringIndex(text, -1) {
		clause := text[start:loc[0]]
		if end := strings.LastIndexAny(clause, ".!?;\n"); end >= 0 {
			clause, bound = clause[end+1:], false
		}
		bound = title == "" || measurementSubject(terms(clause), name, bound)
		if bound && text[loc[0]:loc[1]] == value {
			return true
		}
		start = loc[1]
	}
	return false
}

// Preserve reader formatting when the sole assertion is a quotation
// and the source line names that same visible passage.
func (s *seenIndex) citedVerbatim(draft string) bool {
	if len(s.direct) != 1 {
		return false
	}
	h := s.sources[s.direct[0]]
	if h.Snippet == nil {
		return false
	}
	ids := map[string]bool{h.ID: true, h.DocumentID: true}
	for _, id := range s.products {
		ids[id] = true
	}
	body, citation, _ := strings.Cut(projectPlainAnswer(draft, ids), "\n\n")
	body = strings.ReplaceAll(body, "**", "")
	return strings.TrimSpace(body) != "" && strings.HasSuffix(strings.ToLower(*h.Snippet), strings.ToLower(body)) &&
		(citation == "" || h.Title != "" && citation == "- Source: "+h.Title+".")
}

// Escape marker delimiters in untrusted source data before adding references
// ourselves. Never allow a quoted passage to mint its own card.
var markerEscaper = strings.NewReplacer("[", "［", "]", "］")

func literal(s string) string { return markerEscaper.Replace(s) }
func (e *requestEvidence) validate(ctx context.Context, draft string, structured bool) string {
	e.commitVisible()
	s := e.seen
	var p proposal
	private := json.Unmarshal([]byte(draft), &p) == nil && p.Sections != nil
	malformed := strings.Contains(draft, `"evidence_sections"`) && !private
	// Ordinary answers retain the established marker and caller formatting path.
	// Ambiguous retrieval must not fall through to unverified free-form prose.
	if !s.titleCollision && len(s.constraint.expression) == 0 && !private && !malformed && !s.incomplete && !s.risky && len(s.pending) == 0 && (len(s.direct) == 0 || !structured && s.citedVerbatim(draft)) && !(e.clipped && strings.Contains(draft, "[[")) && !s.unsupportedSpec(draft) {
		return draft
	}
	var lines []string
	cited := map[string]bool{}
	rejected, proposedProducts, acceptedProducts := 0, 0, 0
	docs := map[string]bool{}
	add := func(a assertion) {
		if a.Product != "" {
			proposedProducts++
		}
		d := s.verify(a)
		if d.state != supported && d.state != corroborated {
			rejected++
			slog.DebugContext(ctx, "unsupported claim", "reason", d.state)
			return
		}
		if d.product != "" {
			acceptedProducts++
		}
		line := literal(d.text)
		if structured && d.product != "" {
			line += " [[" + d.product + "]]"
		}
		for _, id := range d.passages {
			docs[s.sources[id].DocumentID] = true
			cited[id] = true
			if structured {
				line += " [[" + id + "]]"
			} else if title := s.sources[id].Title; title != "" {
				line += " (" + literal(title) + ")"
			}
		}
		lines = append(lines, line)
	}
	if private {
		for _, a := range p.Sections {
			add(a)
		}
	}
	// Risky neighbours or document hits can force validation even for
	// a bare catalogue title. Recover only the verified identity.
	ordinary := structured && !private && !malformed && !e.clipped
	if ordinary && !e.customInstructions && strings.TrimSpace(draft) != "" && s.exactTitleRequest() {
		add(assertion{Kind: "identity", Product: s.titleOwner})
	}
	recoveredTitle := ordinary && acceptedProducts > 0
	if ordinary && s.constraint.product {
		for _, id := range resolveResponseMarks(draft, s, maxAnswerCitations).Products {
			add(assertion{Kind: "identity", Product: id})
		}
	}
	if len(lines) == 0 || len(s.direct) > 1 && !recoveredTitle && (!s.constraint.product || acceptedProducts == 0) {
		for _, id := range s.fallbackPassages(cited) {
			add(assertion{Kind: "excerpt", Sources: []string{id}})
		}
	}
	competing := acceptedProducts == 0 && (!private || len(p.Sections) == 0) && len(s.direct) > 1
	clarify := len(lines) == 0 || p.Clarify || competing || len(s.pending) > 0 && !recoveredTitle || rejected > 0
	insufficient := len(lines) == 0
	if s.constraint.product && acceptedProducts == 0 {
		note := "I couldn't verify a specific product with that feature."
		if s.constraint.italian {
			note = "Non ho potuto verificare un prodotto con questa caratteristica."
		}
		lines = append([]string{note}, lines...)
		clarify = true
	}
	if len(s.constraint.qualifier) > 0 && len(lines) > 0 {
		clarify = false
	}
	if clarify {
		question := clarifyEN
		if len(lines) == 0 {
			question = "I couldn’t verify that. " + question
		}
		if s.constraint.italian || strings.EqualFold(p.Language, "it") || italianExcerpt(lines) {
			question = clarifyIT
		}
		lines = append(lines, question)
	}
	if structured && (s.constraint.product || len(s.opened) > 0) {
		obs.AgentAsk(ctx).ProductEvidence(len(s.constraint.qualifier) > 0, private, s.incomplete, len(s.opened), len(s.direct), proposedProducts, acceptedProducts)
	}
	slog.DebugContext(ctx, "answer evidence", "proposed", len(p.Sections), "rejected", rejected, "direct", len(s.direct), "clarification", clarify, "insufficient", insufficient, "distinct_documents", len(docs), "proposed_products", proposedProducts, "supported_products", acceptedProducts, "rejected_products", proposedProducts-acceptedProducts)
	result := strings.Join(lines, "\n\n")
	if e.jsonOutput || !private && json.Valid([]byte(draft)) {
		key := "answer"
		var shape map[string]string
		if !private && !malformed && json.Unmarshal([]byte(draft), &shape) == nil && len(shape) == 1 {
			for k := range shape {
				key = k
			}
		}
		b, _ := json.Marshal(map[string]string{key: result})
		return string(b)
	}
	return result
}

// Presentation only. Language never selects a search channel or a product.
func italianExcerpt(lines []string) bool {
	for _, line := range lines {
		for _, w := range strings.FieldsFunc(strings.ToLower(line), func(r rune) bool { return !unicode.IsLetter(r) }) {
			if w == "della" || w == "del" || w == "sul" || w == "il" || w == "nel" {
				return true
			}
		}
	}
	return false
}

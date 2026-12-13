package agent

import (
	"maps"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/alessiosavi/go-knowledge-graph/internal/chunkread"
	"github.com/alessiosavi/go-knowledge-graph/internal/graph"
	"github.com/alessiosavi/go-knowledge-graph/internal/productobs"
)

// Excerpt is the text of a passage returned by a tool.
type Excerpt struct {
	Tool      string
	Text      string
	Truncated bool
}

type answerCardText struct {
	Tool string `json:"tool"`
	graph.ProductText
	ExcerptCut bool `json:"excerpt_cut,omitempty"`
}

// Link is the association between a returned product and a passage.
type Link struct {
	ProductID           string
	Via                 []string
	OutsideReturnedText bool
	Kind                string
}

type nameEvidence struct {
	span                    string
	ambiguous, corroborated bool
	// Hold only fitted get_product responses until independent confirmation.
	opened []nameDetail
}

type nameDetail struct {
	tool string
	out  productDetailOut
}

type seenIndex struct {
	constraint                 evidenceConstraint
	sources                    map[string]searchHitOut
	direct                     []string
	opened                     map[string]productDetailOut
	exact, confirmedNames      map[string]bool
	covered, incomplete, risky bool
	question                   []string
	rawQuestion                string
	titleOwner                 string
	titleCollision             bool
	reference                  string
	referenceTitle             []string
	pending                    map[string]*nameEvidence
	products                   map[string]string
	graphProducts              map[string]string
	productStores              map[string]struct{}
	texts                      map[string][]answerCardText
	excerpts                   map[string][]Excerpt
	links                      map[string][]Link
	observedProducts           map[string]struct{}
	observedChunks             map[string]string
}

func newSeenIndex() *seenIndex {
	return &seenIndex{
		sources: map[string]searchHitOut{}, opened: map[string]productDetailOut{}, exact: map[string]bool{}, confirmedNames: map[string]bool{},
		pending:       make(map[string]*nameEvidence),
		products:      make(map[string]string),
		graphProducts: make(map[string]string),
		productStores: make(map[string]struct{}),
		texts:         make(map[string][]answerCardText),
		excerpts:      make(map[string][]Excerpt),
		links:         make(map[string][]Link),
	}
}

func (s *seenIndex) Product(token string) (productID string, ok bool) {
	productID, ok = s.products[token]
	return
}

func (s *seenIndex) Texts(productID string) []answerCardText { return s.texts[productID] }

func (s *seenIndex) Chunk(token string) bool { return len(s.excerpts[token]) != 0 }

func (s *seenIndex) Excerpts(chunkID string) []Excerpt { return s.excerpts[chunkID] }

func (s *seenIndex) Links(chunkID string) []Link { return s.links[chunkID] }

func (s *seenIndex) KnownIDs() []string {
	ids := make([]string, 0, len(s.products)+len(s.excerpts))
	ids = slices.AppendSeq(ids, maps.Keys(s.products))
	ids = slices.AppendSeq(ids, maps.Keys(s.excerpts))
	slices.Sort(ids)
	return slices.Compact(ids)
}

func (s *seenIndex) addProduct(id, productID string) {
	if productID == "" {
		return
	}
	if p := s.pending[productID]; p != nil {
		if len(p.opened) == 0 || p.ambiguous && !p.corroborated {
			return
		}
		delete(s.pending, productID)
		s.confirmedNames[productID] = true
		for _, d := range p.opened {
			s.recordProductDetail(d.tool, d.out)
		}
	}
	s.registerProduct(id, productID)
}

func (s *seenIndex) registerProduct(id, productID string) {
	if s.observedProducts != nil {
		s.observedProducts[productID] = struct{}{}
	}
	s.products[productID] = productID
	s.recordProductStore(productID)
	if id != "" {
		s.products[id] = productID
		s.graphProducts[id] = productID
	}
}

func (s *seenIndex) recordProductStore(productID string) {
	if store, err := productobs.ProductStoreFromID(productID); err == nil {
		s.productStores[store] = struct{}{}
	}
}

func (s *seenIndex) recordProducts(products []graph.Product) {
	for _, product := range products {
		s.observeTitle(product.ProductID, product.Title)
		s.addProduct(product.ID, product.ProductID)
	}
}

func (s *seenIndex) addProductText(productID string, entry answerCardText) {
	if productID == "" {
		return
	}
	for _, prior := range s.texts[productID] {
		if prior.Tool == entry.Tool && prior.Key == entry.Key && prior.Text == entry.Text {
			return
		}
	}
	s.texts[productID] = append(s.texts[productID], entry)
}

func (s *seenIndex) addExcerpt(id string, excerpt Excerpt) {
	if id == "" {
		return
	}
	for _, prior := range s.excerpts[id] {
		if prior.Text == excerpt.Text {
			return
		}
	}
	s.excerpts[id] = append(s.excerpts[id], excerpt)
}

func (s *seenIndex) recordExcerpt(id, docID string, excerpt Excerpt) {
	s.addExcerpt(id, excerpt)
	if s.observedChunks != nil && id != "" {
		s.observedChunks[id] = docID
	}
}

func (s *seenIndex) addLink(chunkID string, link Link) {
	if chunkID == "" || link.ProductID == "" {
		return
	}
	for _, prior := range s.links[chunkID] {
		if prior.ProductID == link.ProductID && prior.Kind == link.Kind &&
			prior.OutsideReturnedText == link.OutsideReturnedText && slices.Equal(prior.Via, link.Via) {
			return
		}
	}
	s.links[chunkID] = append(s.links[chunkID], link)
}

func (s *seenIndex) recordProductContext(tool string, c productContext) {
	if c.independent || c.Incomplete {
		s.record(tool, searchOut{Context: c.Context, independent: c.independent, Incomplete: c.Incomplete})
	}
}

// Use the catalogue's exact fold after finding candidate windows. Mention
// matching alone ignores punctuation that can distinguish two identifiers.
func (s *seenIndex) matchesIdentifier(features []graph.ProductEvidence) bool {
	keys := make(map[string]bool)
	for _, f := range features {
		if f.Feature.Kind != "code" || f.Conflict || f.ReleaseID == "" {
			continue
		}
		values := f.Items
		if len(values) == 0 {
			values = []string{f.Raw}
		}
		for _, value := range values {
			keys[productobs.Fold("code", value)] = true
		}
	}
	windows := make(map[string]bool, len(keys))
	for value := range keys {
		windows[productobs.CodeKey(value)] = true
	}
	for _, m := range productobs.MatchCodes(s.rawQuestion, windows) {
		if keys[productobs.Fold("code", m.Text)] {
			return true
		}
		// MatchCodes includes a sentence-ending period in the window.
		// Only strip that terminal mark, never internal code punctuation.
		if text, ok := strings.CutSuffix(m.Text, "."); ok && keys[productobs.Fold("code", text)] {
			return true
		}
	}
	return false
}

// Only a whole, punctuation-preserving title can stand on its own as
// an identity request. A second visible owner blocks automatic selection,
// even if the model opens only one of the records.
func (s *seenIndex) observeTitle(id, title string) {
	if id == "" || title == "" || !strings.EqualFold(strings.TrimSpace(s.rawQuestion), strings.TrimSpace(title)) {
		return
	}
	if s.titleOwner != "" && s.titleOwner != id {
		s.titleCollision = true
	}
	s.titleOwner = id
}

func (s *seenIndex) exactTitleRequest() bool {
	if s.titleOwner == "" || s.titleCollision || len(s.constraint.expression) > 0 {
		return false
	}
	record, ok := s.opened[s.titleOwner]
	return ok && record.SelectedVariant == "" && record.selectedVariant == "" &&
		strings.EqualFold(strings.TrimSpace(s.rawQuestion), strings.TrimSpace(record.Title))
}

// record indexes typed entries after fitting and the verified variant that resolved a product lookup.
func (s *seenIndex) record(tool string, result any) {
	switch out := result.(type) {
	case searchOut:
		s.covered = s.covered || out.independent
		s.incomplete = s.incomplete || out.Incomplete
		for _, hit := range slices.Concat(out.Hits, out.Catalogue, out.Context, out.Suggestions) {
			s.evidenceHit(hit)
			switch hit.Kind {
			case "product":
				s.observeTitle(hit.ProductID, hit.Title)
				if hit.Match == "name" || hit.Ambiguous {
					// A suggestion alone must never enter graph ID, variant, prefix
					// recovery, or persisted conversation evidence maps.
					if hit.ProductID != "" {
						// A prior meaning result or a replayed card is not independent
						// confirmation of the user's intended interpretation.
						if hit.Ambiguous {
							for token, id := range s.products {
								if id == hit.ProductID {
									delete(s.products, token)
								}
							}
							for token, id := range s.graphProducts {
								if id == hit.ProductID {
									delete(s.graphProducts, token)
								}
							}
							delete(s.observedProducts, hit.ProductID)
						}
						if _, known := s.products[hit.ProductID]; known {
							continue
						}
						pending := s.pending[hit.ProductID]
						if pending == nil {
							pending = &nameEvidence{}
							s.pending[hit.ProductID] = pending
						}
						if hit.Ambiguous || !pending.ambiguous {
							pending.span = hit.NameSpan
						}
						pending.ambiguous = pending.ambiguous || hit.Ambiguous
						if prior, ok := s.opened[hit.ProductID]; ok {
							pending.opened = []nameDetail{{"get_product", prior}}
							pending.corroborated = pending.corroborated || s.supportsName(pending.span, prior.Product)
						}
						for _, links := range s.links {
							for _, link := range links {
								if link.ProductID == hit.ProductID && !link.OutsideReturnedText && slices.Contains(link.Via, "code") {
									pending.corroborated = true
								}
							}
						}
						s.addProduct(hit.ID, hit.ProductID)
					}
					continue
				}
				s.addProduct(hit.ID, hit.ProductID)
				if hit.Key != nil && hit.Excerpt != nil {
					s.addProductText(hit.ProductID, answerCardText{
						Tool: tool,
						ProductText: graph.ProductText{
							Key:           *hit.Key,
							Text:          *hit.Excerpt,
							TextTruncated: hit.TextTruncated != nil && *hit.TextTruncated,
							Checked:       hit.Checked != nil && *hit.Checked,
						},
						ExcerptCut: hit.ExcerptCut != nil && *hit.ExcerptCut,
					})
				}
			case "chunk":
				if hit.Snippet != nil {
					s.recordExcerpt(hit.ID, hit.DocumentID, Excerpt{Tool: tool, Text: *hit.Snippet})
				}
			}
		}
	case featureProductsOut:
		s.recordProductContext(tool, out.productContext)
		for _, hit := range out.Hits {
			id := hit.Product.ProductID
			s.observeTitle(id, hit.Product.Title)
			if id != "" && len(out.Hits) == 1 && !out.continuation && out.Cursor == "" && !hit.EvidenceTruncated && s.matchesIdentifier(hit.Evidence) {
				s.exact[id] = true
				if pending := s.pending[id]; pending != nil {
					pending.corroborated = true
				}
			}
			s.addProduct(hit.Product.ID, id)
		}
	case meaningProductsOut:
		s.recordProductContext(tool, out.productContext)
		for _, hit := range out.Hits {
			s.risky = true
			s.observeTitle(hit.ProductID, hit.Title)
			s.addProduct(hit.ID, hit.ProductID)
			for _, match := range hit.Matched {
				s.addProductText(hit.ProductID, answerCardText{
					Tool: tool, ProductText: match.ProductText, ExcerptCut: match.ExcerptCut,
				})
			}
		}
	case productDetailOut:
		s.observeTitle(out.ProductID, out.Title)
		s.recordProductContext(tool, out.productContext)
		if out.ProductID == "" {
			return
		}
		if p := s.pending[out.ProductID]; p != nil {
			p.opened = append(p.opened, nameDetail{tool, out})
			p.corroborated = p.corroborated || s.supportsName(p.span, out.Product)
			s.addProduct(out.ID, out.ProductID)
			return
		}
		s.recordProductDetail(tool, out)
	case chunkread.Result:
		for _, chunk := range out.Chunks {
			s.evidenceHit(searchHitOut{ID: chunk.ID, Kind: "chunk", DocumentID: chunk.DocID, Snippet: &chunk.Text, Title: chunk.DocumentTitle, DocumentDate: chunk.DocumentDate})
			s.recordExcerpt(chunk.ID, chunk.DocID, Excerpt{Tool: tool, Text: chunk.Text, Truncated: chunk.Truncated})
			if chunk.Products == nil {
				continue
			}
			for _, product := range *chunk.Products {
				if product.OutsideReturnedText {
					continue
				}
				if p := s.pending[product.ProductID]; p != nil && slices.Contains(product.Via, "code") {
					p.corroborated = true
				}
				s.addProduct(product.ID, product.ProductID)
				// Keep independently returned links in either tool order.
				// buildMarkedAnswer emits them only for verified cards.
				s.addLink(chunk.ID, Link{ProductID: product.ProductID, Via: product.Via})
			}
		}
	}
}

// Compare against the user's words, never a model-generated reformulation.
// Only an independent brand or category token can disambiguate the span.
func (s *seenIndex) supportsName(span string, p graph.Product) bool {
	context := graph.ProductSearchTokens(graph.FoldProductSearchText(strings.Join([]string{p.Brand, p.Category, p.Subcategory}, " ")))
	terms := strings.Fields(span)
	if !containsWords(s.question, terms) {
		return false
	}
	for _, w := range s.question {
		if utf8.RuneCountInString(w) >= 4 && !graph.IsProductSearchStopword(w) && !slices.Contains(terms, w) && slices.Contains(context, w) {
			return true
		}
	}
	return false
}

func (s *seenIndex) recordProductDetail(tool string, out productDetailOut) {
	s.opened[out.ProductID] = out
	s.registerProduct(out.ID, out.ProductID)
	addVariant := func(id string) {
		if id != "" {
			s.products[id] = out.ProductID
			s.products[productobs.ProductID(out.Store, id)] = out.ProductID
		}
	}
	addVariant(out.selectedVariant)
	for _, variant := range out.Variants {
		addVariant(variant.ProductID)
	}
	if out.ProductTextFields != nil {
		for _, entry := range out.Texts {
			s.addProductText(out.ProductID, answerCardText{Tool: tool, ProductText: entry})
		}
	}
	for _, page := range out.Pages {
		for _, id := range page.ChunkIDs {
			s.addLink(id, Link{ProductID: out.ProductID, Kind: "page"})
		}
	}
	if out.ProductMentionFields != nil {
		for _, mention := range out.Mentions {
			s.recordExcerpt(mention.ChunkID, mention.DocID, Excerpt{Tool: tool, Text: mention.Excerpt})
			s.addLink(mention.ChunkID, Link{ProductID: out.ProductID, Kind: "mention"})
		}
	}
}

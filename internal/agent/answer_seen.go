package agent

import (
	"maps"
	"slices"

	"github.com/alessiosavi/go-knowledge-graph/internal/chunkread"
	"github.com/alessiosavi/go-knowledge-graph/internal/graph"
	"github.com/alessiosavi/go-knowledge-graph/internal/productobs"
	"github.com/alessiosavi/go-knowledge-graph/internal/search"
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

type seenIndex struct {
	products         map[string]string
	graphProducts    map[string]string
	productStores    map[string]struct{}
	texts            map[string][]answerCardText
	excerpts         map[string][]Excerpt
	links            map[string][]Link
	observedProducts map[string]struct{}
	observedChunks   map[string]string
}

func newSeenIndex() *seenIndex {
	return &seenIndex{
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

func (s *seenIndex) Chunk(token string) bool {
	_, seen := s.excerpts[token]
	return seen
}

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
	s.recordChunk(id, docID)
}

// A search reference is citable even before its own text has been opened.
func (s *seenIndex) recordChunk(id, docID string) {
	if id == "" {
		return
	}
	if !s.Chunk(id) {
		s.excerpts[id] = nil
	}
	if s.observedChunks != nil {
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

// record indexes typed entries after fitting and the verified variant that resolved a product lookup.
func (s *seenIndex) record(tool string, result any) {
	switch out := result.(type) {
	case searchOut:
		for _, hit := range out.Hits {
			switch hit.Kind {
			case "product":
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
				for _, ref := range hit.SameText {
					s.recordChunk(ref.ID, ref.DocID)
				}
			}
		}
	case graph.ProductSearchResult:
		for _, hit := range out.Hits {
			s.addProduct(hit.Product.ID, hit.Product.ProductID)
		}
	case search.ProductQueryResult:
		for _, hit := range out.Hits {
			s.addProduct(hit.ID, hit.ProductID)
			for _, match := range hit.Matched {
				s.addProductText(hit.ProductID, answerCardText{
					Tool: tool, ProductText: match.ProductText, ExcerptCut: match.ExcerptCut,
				})
			}
		}
	case productDetailOut:
		s.addProduct(out.ID, out.ProductID)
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
	case chunkread.Result:
		for _, chunk := range out.Chunks {
			s.recordExcerpt(chunk.ID, chunk.DocID, Excerpt{Tool: tool, Text: chunk.Text, Truncated: chunk.Truncated})
			if chunk.Products == nil {
				continue
			}
			for _, product := range *chunk.Products {
				s.addProduct(product.ID, product.ProductID)
				s.addLink(chunk.ID, Link{ProductID: product.ProductID, Via: product.Via, OutsideReturnedText: product.OutsideReturnedText})
			}
		}
	}
}

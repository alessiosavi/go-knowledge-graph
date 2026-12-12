package graph

import (
	"cmp"
	"context"
	"maps"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

type ProductSuggestion struct {
	Product   Product `json:"product"`
	Match     string  `json:"match"`
	Span      string  `json:"span,omitempty"`
	strength  int
	competes  bool
	Ambiguous bool `json:"ambiguous,omitempty"`
}

type ProductDiscovery struct {
	Base, Names []ProductSuggestion
	Partial     bool
}

func (s *Store) DiscoverProducts(ctx context.Context, q, domain string, limit int) (ProductDiscovery, error) {
	if len(TextQueryWords(q)) == 0 || limit <= 0 {
		return ProductDiscovery{}, ctx.Err()
	}
	index, err := s.LoadProductLinkIndex(ctx)
	if err != nil {
		return ProductDiscovery{}, err
	}
	return index.DiscoverProducts(ctx, q, domain, limit)
}

// BuildCatalogueDiscovery constructs an immutable in-memory catalogue for
// offline evaluation. Only the supplied products and codes are visible.
func BuildCatalogueDiscovery(ctx context.Context, products []Product, codes []ProductIdentifierObservation) (*ProductLinkIndex, error) {
	idx := &ProductLinkIndex{}
	budget := productLinkBudget{maxRows: maxProductLinkRows}
	for _, p := range products {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		idx.addProductSearchRow(p, &budget)
		if idx.searchOff {
			return nil, ErrProductLinkSearchTooLarge
		}
	}
	var err error
	idx.code, err = buildProductMentionIndex(ctx, codes, true)
	if err != nil {
		return nil, err
	}
	idx.buildDiscovery(ctx)
	return idx, ctx.Err()
}

func (index *ProductLinkIndex) buildDiscovery(ctx context.Context) {
	index.postings = titlePostings(ctx, index.searchRows, 16<<20)
	index.discovery = buildNameIndexes(ctx, index.searchRows, true, 32<<20)
}

func (index *ProductLinkIndex) DiscoverProducts(ctx context.Context, q, domain string, limit int) (ProductDiscovery, error) {
	var out ProductDiscovery
	words := ProductSearchTokens(FoldProductSearchText(q))
	if len(words) == 0 || limit <= 0 {
		return out, nil
	}
	products, err := index.searchProducts(ctx, words, domain, limit)
	if err != nil {
		return out, err
	}
	seen := map[string]bool{}
	if index.code != nil {
		for _, m := range index.code.Match(q) {
			if (domain == "" || domain == m.Product.Domain) && !seen[m.Product.ID] {
				out.Base = append(out.Base, ProductSuggestion{Product: m.Product, Match: "code", Span: m.Text})
				seen[m.Product.ID] = true
				if len(out.Base) == limit {
					break
				}
			}
		}
	}
	for _, p := range products {
		if seen[p.ID] || len(out.Base) >= limit {
			continue
		}
		match := "title"
		if strings.Contains(productSearchPhrase(words), productSearchPhrase(ProductSearchTokens(FoldProductSearchText(p.Title)))) {
			match = "exact"
		}
		out.Base = append(out.Base, ProductSuggestion{Product: p, Match: match})
	}
	// The legacy title ranker intentionally ignores a one-word title
	// inside a sentence. Append a unique whole title from the authorized
	// postings only after preserving the existing title and code results.
	if len(words) > 1 {
		for _, w := range words {
			if len(out.Base) >= limit {
				break
			}
			bucket := index.postings[w]
			if utf8.RuneCountInString(w) < 5 || len(bucket) > 30 {
				continue
			}
			var owner *Product
			for _, i := range bucket {
				row := &index.searchRows[i]
				if len(row.title) != 1 || domain != "" && row.product.Domain != domain {
					continue
				}
				if owner != nil {
					owner = nil
					break
				}
				owner = &row.product
			}
			if owner != nil && !seen[owner.ID] {
				seen[owner.ID] = true
				out.Base = append(out.Base, ProductSuggestion{Product: *owner, Match: "exact", Span: w})
			}
		}
	}
	out.Partial = index.fieldsPartial || index.codeErr != nil || index.discovery == nil
	// Keep completed title and code hits when spelling work runs out of
	// time. Leave the caller room to merge and return those results.
	budget := 50 * time.Millisecond
	if deadline, ok := ctx.Deadline(); ok {
		budget = min(budget, time.Until(deadline)-5*time.Millisecond)
	}
	names, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	hits := map[int]nameMatch{}
	remaining := 8192
	domains := []string{domain}
	if domain == "" {
		domains = slices.Sorted(maps.Keys(index.discovery))
	}
	for _, d := range domains {
		idx, ok := index.discovery[d]
		if !ok {
			continue
		}
		if idx == nil {
			out.Partial = true
			continue
		}
		out.Partial = out.Partial || idx.partial
		if !idx.match(names, words, hits, &remaining) {
			out.Partial = true
			return out, ctx.Err()
		}
	}
	ranked := slices.Collect(maps.Values(hits))
	slices.SortFunc(ranked, func(a, b nameMatch) int {
		x, y := index.searchRows[a.row], index.searchRows[b.row]
		return cmp.Or(a.compare(b), cmp.Compare(x.length, y.length), cmp.Compare(x.product.Store, y.product.Store), cmp.Compare(x.product.ProductID, y.product.ProductID), cmp.Compare(x.product.ID, y.product.ID))
	})
	for _, h := range ranked {
		row := index.searchRows[h.row]
		if numericConflict(words, h.span, row) || h.reason != "separator" && conflictsWithSuffix(words, h.span, row.title) {
			continue
		}
		// Retain edit candidates even when they compete with an exact
		// observed name. Require another matching word to suggest one.
		_, competes := index.discovery[row.product.Domain].compact[strings.ReplaceAll(h.span, " ", "")]
		out.Names = append(out.Names, ProductSuggestion{Product: row.product, Match: h.reason, Span: h.span, strength: h.rank, competes: h.reason == "edit" && competes, Ambiguous: h.ambiguous})
		if len(out.Names) == min(5, limit) {
			break
		}
	}
	return out, ctx.Err()
}

func numericConflict(words []string, span string, row searchableProduct) bool {
	for _, word := range words {
		if nameDigits(word) == "" || slices.Contains(strings.Fields(span), word) {
			continue
		}
		if slices.Contains(row.title, word) || slices.ContainsFunc(row.aliases, func(words []string) bool { return slices.Contains(words, word) }) {
			continue
		}
		return true
	}
	return false
}

// An explicit model suffix is stronger than edit distance. A single letter
// may be the first letter of a repeated suffix, but cannot select a sibling.
func conflictsWithSuffix(query []string, span string, title []string) bool {
	if len(query) < 2 {
		return false
	}
	suffix := query[len(query)-1]
	if utf8.RuneCountInString(suffix) > 2 {
		return false
	}
	if !strings.HasSuffix(productSearchPhrase(query), " "+span+" "+suffix+" ") {
		return false
	}
	return !slices.ContainsFunc(title, func(w string) bool {
		if nameDigits(suffix) != "" {
			return w == suffix || strings.HasSuffix(w, suffix) && nameDigits(w) == nameDigits(suffix)
		}
		return len(w) <= 2 && strings.HasPrefix(w, suffix)
	})
}

// MergeProductNames interleaves a bounded number of suggestions with the
// existing title and meaning ranking. Preserve the leading exact match and
// the ordinary interpretation of an ambiguous query.
func MergeProductNames(base, names []ProductSuggestion, limit int) []ProductSuggestion {
	ordered := make([]ProductSuggestion, 0, limit)
	seen := map[string]bool{}
	add := func(h ProductSuggestion) {
		if len(ordered) < limit && !seen[h.Product.ID] {
			if h.Match == "meaning" || h.Match == "title" {
				for _, candidate := range names {
					if candidate.Product.ID == h.Product.ID {
						h = candidate
						break
					}
				}
			}
			ordered = append(ordered, h)
			seen[h.Product.ID] = true
		}
	}
	// Prefer agreement with the leading independent ranking within a
	// spelling tier. Never let a repeat meaning hit clear a name warning.
	if len(base) > 0 && len(names) > 0 {
		for i, h := range names {
			if h.strength != names[0].strength {
				break
			}
			if base[0].Product.ID == h.Product.ID {
				names = slices.Clone(names)
				names[0], names[i] = h, names[0]
				break
			}
		}
	}
	for len(base) > 0 && (base[0].Match == "exact" || base[0].Match == "code") {
		add(base[0])
		base = base[1:]
	}
	if len(base) > 0 && len(names) > 0 && names[0].Ambiguous && base[0].Product.ID != names[0].Product.ID {
		add(base[0])
		base = base[1:]
	}
	for i, h := range names[:min(len(names), 5)] {
		add(h)
		if i < len(base) {
			add(base[i])
		}
	}
	for _, h := range base {
		add(h)
	}
	return ordered
}

// AdditionalName selects one independent suggestion after the ordinary prefix.
// Its coverage is a discovery constraint only, never proof of identity.
func AdditionalName(q string, names []ProductSuggestion, ordinary []string) (ProductSuggestion, bool) {
	words := ProductSearchTokens(FoldProductSearchText(q))
	for _, h := range names {
		p := h.Product
		if slices.Contains(ordinary, p.ID) {
			continue
		}
		tokens := ProductSearchTokens(FoldProductSearchText(strings.Join([]string{h.Span, p.Title, p.Brand, p.Category, p.Subcategory}, " ")))
		covered := 0
		for _, w := range words {
			if slices.Contains(tokens, w) {
				covered++
			}
		}
		if covered > 0 && covered*2 >= len(words) && (!h.competes || covered > len(strings.Fields(h.Span))) {
			h.Ambiguous = true
			return h, true
		}
	}
	return ProductSuggestion{}, false
}

package graph

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
)

// MaxProductNameCandidates bounds the ranked products copied per name for the
// answer prompt's small catalogue block. Total still counts the entire bucket.
const MaxProductNameCandidates = 32

const (
	maxProductNameRows  = 50_000
	maxProductNameBytes = 32 << 20
	maxProductNames     = 4
	maxProductNameWords = 5
)

// ErrProductNamesTooLarge indicates that the snapshot exceeded the name index's cap.
var ErrProductNamesTooLarge = errors.New("product name index too large")

// ProductNameMatches lists title-prefix matches in question order.
type ProductNameMatches []ProductNameMatch

type ProductNameMatch struct {
	Span     string
	Total    int
	Products []Product
}

type productNamePrefix struct {
	domain, span string
}

// The first lookup starts the prefix build and publishes it by closing done.
// A caller can time out while the bounded build finishes for later callers.
type productNameIndex struct {
	once     sync.Once
	done     chan struct{}
	prefixes map[productNamePrefix][]int
	err      error
}

func buildProductNamePrefixes(rows []searchableProduct, maxRows, maxBytes int) (map[productNamePrefix][]int, error) {
	// Charge the temporary folded-title string headers (16 bytes on 64-bit Go).
	bytes := len(rows) * 16
	if len(rows) > maxRows || bytes > maxBytes {
		return nil, ErrProductNamesTooLarge
	}
	foldedTitles := make([]string, len(rows))
	prefixes := make(map[productNamePrefix][]int)
	for i, row := range rows {
		tokens := row.title
		if row.product.Domain == "" || len(tokens) < 2 || IsProductSearchStopword(tokens[0]) {
			continue
		}
		// The ranking uses the full folded title, including its punctuation.
		folded := FoldProductSearchText(row.product.Title)
		if len(folded) > maxBytes-bytes {
			return nil, ErrProductNamesTooLarge
		}
		bytes += len(folded)
		foldedTitles[i] = folded
		for n := 2; n <= min(len(tokens), maxProductNameWords); n++ {
			if IsProductSearchStopword(tokens[n-1]) {
				continue
			}
			span := strings.Join(tokens[:n], " ")
			// Charge every posting for the key and bucket storage, even
			// when several products share a prefix.
			cost := len(span) + 128
			if cost > maxBytes-bytes {
				return nil, ErrProductNamesTooLarge
			}
			bytes += cost
			key := productNamePrefix{domain: row.product.Domain, span: span}
			prefixes[key] = append(prefixes[key], i)
		}
	}
	// The shortest possible title in each prefix bucket is an exact match.
	compare := func(a, b int) int {
		return cmp.Or(
			cmp.Compare(len(rows[a].title), len(rows[b].title)),
			cmp.Compare(foldedTitles[a], foldedTitles[b]),
			cmp.Compare(rows[a].product.Store, rows[b].product.Store),
			cmp.Compare(rows[a].product.ProductID, rows[b].product.ProductID),
		)
	}
	for _, matches := range prefixes {
		slices.SortFunc(matches, compare)
	}
	return prefixes, nil
}

// MatchProductNames finds catalogue title prefixes in the current text for
// the stores bound to domain.
func (s *Store) MatchProductNames(ctx context.Context, text, domain string) (ProductNameMatches, error) {
	if domain == "" || strings.TrimSpace(text) == "" {
		return nil, nil
	}
	snapshot, err := s.LoadProductLinkIndex(ctx)
	if err != nil {
		return nil, err
	}
	return snapshot.matchProductNames(ctx, text, domain, maxProductNameRows, maxProductNameBytes)
}

func (index *ProductLinkIndex) matchProductNames(ctx context.Context, text, domain string, maxRows, maxBytes int) (ProductNameMatches, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if index.searchOff {
		return nil, ErrProductLinkSearchTooLarge
	}
	names := &index.names
	names.once.Do(func() {
		names.done = make(chan struct{})
		go func() {
			names.prefixes, names.err = buildProductNamePrefixes(index.searchRows, maxRows, maxBytes)
			close(names.done)
		}()
	})
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-names.done:
	}
	if names.err != nil {
		return nil, names.err
	}
	var matches ProductNameMatches
	for clause := range strings.FieldsFuncSeq(text, productNameClauseBreak) {
		words := ProductSearchTokens(FoldProductSearchText(clause))
		for pos := 0; pos+1 < len(words); {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			n, span, rows := names.longestPrefix(words[pos:], domain)
			pos += n
			if rows == nil || slices.ContainsFunc(matches, func(m ProductNameMatch) bool { return m.Span == span }) {
				continue
			}
			products := make([]Product, min(len(rows), MaxProductNameCandidates))
			for i := range products {
				products[i] = index.searchRows[rows[i]].product
			}
			matches = append(matches, ProductNameMatch{Span: span, Total: len(rows), Products: products})
			if len(matches) == maxProductNames {
				return matches, ctx.Err()
			}
		}
	}
	return matches, ctx.Err()
}

func productNameClauseBreak(r rune) bool {
	switch r {
	case '.', ',', ';', ':', '?', '!', '(', ')', '\n', '\r', '\v', '\f', '\u0085', '\u2028', '\u2029':
		return true
	default:
		return false
	}
}

func (index *productNameIndex) longestPrefix(words []string, domain string) (int, string, []int) {
	if !IsProductSearchStopword(words[0]) {
		for n := min(len(words), maxProductNameWords); n >= 2; n-- {
			if IsProductSearchStopword(words[n-1]) {
				continue
			}
			span := strings.Join(words[:n], " ")
			if rows := index.prefixes[productNamePrefix{domain: domain, span: span}]; len(rows) != 0 {
				return n, span, rows
			}
		}
	}
	return 1, "", nil
}

package graph

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
)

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

// productNameIndex stages bound rows from the snapshot transaction. The first
// lookup starts the prefix build, which publishes its result by closing done.
// A caller can time out while the bounded build finishes for later callers.
type productNameIndex struct {
	maxRows      int
	maxBytes     int
	rows         []Product
	bytes        int
	sourceCapped bool

	once     sync.Once
	done     chan struct{}
	prefixes map[productNamePrefix][]int
	err      error
}

func (index *productNameIndex) add(p Product) {
	if index.sourceCapped || p.Domain == "" {
		return
	}
	// Include headroom for the product slice and temporary title ranks.
	cost := p.linkRowBytes() + 320
	if len(index.rows) >= index.maxRows || cost > index.maxBytes-index.bytes {
		index.rows, index.sourceCapped = nil, true
		return
	}
	index.rows = append(index.rows, p)
	index.bytes += cost
}

func (index *productNameIndex) build() error {
	if index.sourceCapped {
		return ErrProductNamesTooLarge
	}
	type titleRank struct {
		folded string
		tokens int
	}
	ranks := make([]titleRank, len(index.rows))
	prefixes := make(map[productNamePrefix][]int)
	bytes := index.bytes
	for i, product := range index.rows {
		folded := foldProductSearchText(product.Title)
		tokens := productSearchTokens(folded)
		if len(tokens) < 2 || isProductSearchStopword(tokens[0]) {
			continue
		}
		if len(folded) > index.maxBytes-bytes {
			return ErrProductNamesTooLarge
		}
		bytes += len(folded)
		ranks[i] = titleRank{folded: folded, tokens: len(tokens)}
		for n := 2; n <= min(len(tokens), maxProductNameWords); n++ {
			if isProductSearchStopword(tokens[n-1]) {
				continue
			}
			span := strings.Join(tokens[:n], " ")
			// Charge every posting for the key and bucket storage, even
			// when several products share a prefix.
			cost := len(span) + 128
			if cost > index.maxBytes-bytes {
				return ErrProductNamesTooLarge
			}
			bytes += cost
			key := productNamePrefix{domain: product.Domain, span: span}
			prefixes[key] = append(prefixes[key], i)
		}
	}
	// The shortest possible title in each prefix bucket is an exact match.
	compare := func(a, b int) int {
		return cmp.Or(
			cmp.Compare(ranks[a].tokens, ranks[b].tokens),
			cmp.Compare(ranks[a].folded, ranks[b].folded),
			cmp.Compare(index.rows[a].Store, index.rows[b].Store),
			cmp.Compare(index.rows[a].ProductID, index.rows[b].ProductID),
		)
	}
	for _, matches := range prefixes {
		slices.SortFunc(matches, compare)
	}
	index.prefixes = prefixes
	return nil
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
	if snapshot.names == nil {
		return nil, nil
	}
	return snapshot.names.match(ctx, text, domain)
}

func (index *productNameIndex) match(ctx context.Context, text, domain string) (ProductNameMatches, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	index.once.Do(func() {
		index.done = make(chan struct{})
		go func() {
			index.err = index.build()
			if index.err != nil {
				index.rows = nil
			}
			close(index.done)
		}()
	})
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-index.done:
	}
	if index.err != nil {
		return nil, index.err
	}
	var matches ProductNameMatches
	for clause := range strings.FieldsFuncSeq(text, productNameClauseBreak) {
		words := productSearchTokens(foldProductSearchText(clause))
		for pos := 0; pos+1 < len(words); {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			n, span, rows := index.longestPrefix(words[pos:], domain)
			pos += n
			if rows == nil || slices.ContainsFunc(matches, func(m ProductNameMatch) bool { return m.Span == span }) {
				continue
			}
			products := make([]Product, len(rows))
			for i, row := range rows {
				products[i] = index.rows[row]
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
	if !isProductSearchStopword(words[0]) {
		for n := min(len(words), maxProductNameWords); n >= 2; n-- {
			if isProductSearchStopword(words[n-1]) {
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

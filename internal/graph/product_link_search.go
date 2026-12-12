package graph

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
)

// ErrProductLinkSearchTooLarge indicates that the snapshot exceeded the search leg's cap.
var ErrProductLinkSearchTooLarge = errors.New("product link search index too large")

type searchableProduct struct {
	aliases     [][]string
	product     Product
	title       []string
	titlePhrase string
	brandPhrase string
	length      int
}

// FoldProductSearchText normalizes case and accents for catalogue title matching.
func FoldProductSearchText(text string) string {
	lower := strings.ToLower(norm.NFKC.String(text))
	// Same mark rule as fold keys: Latin diacritics go, marks of other scripts stay.
	return norm.NFC.String(string(stripFoldKeyLatinMarks([]rune(norm.NFD.String(lower)))))
}

// ProductSearchTokens breaks folded catalogue text into words.
func ProductSearchTokens(folded string) []string {
	return strings.FieldsFunc(folded, func(r rune) bool {
		// Marks left by the fold (non-Latin scripts) belong to their word.
		return !unicode.IsLetter(r) && !unicode.IsNumber(r) && !unicode.IsMark(r)
	})
}

func productSearchPhrase(tokens []string) string {
	if len(tokens) == 0 {
		return ""
	}
	// Spaces mark token boundaries for exact and contiguous matches.
	return " " + strings.Join(tokens, " ") + " "
}

func (index *ProductLinkIndex) addProductSearchRow(p Product, budget *productLinkBudget) {
	foldedTitle := FoldProductSearchText(p.Title)
	title := ProductSearchTokens(foldedTitle)
	if len(title) == 0 {
		return
	}
	titlePhrase := productSearchPhrase(title)
	brandPhrase := productSearchPhrase(ProductSearchTokens(FoldProductSearchText(p.Brand)))
	// Title tokens share foldedTitle's backing string and each retains a
	// string header (16 bytes on 64-bit Go).
	bytes := p.linkRowBytes() + len(foldedTitle) + len(titlePhrase) + len(brandPhrase) + 16*len(title)
	if !budget.add(bytes) {
		index.searchRows, index.searchOff = nil, true
		return
	}
	index.searchRows = append(index.searchRows, searchableProduct{
		product: p, title: title, titlePhrase: titlePhrase, brandPhrase: brandPhrase, length: utf8.RuneCountInString(p.Title),
	})
}

// SearchProductLinks searches product titles in the immutable link snapshot.
// Only bound stores are indexed. An empty domain searches every binding.
func (s *Store) SearchProductLinks(ctx context.Context, query, domain string, limit int) ([]Product, error) {
	words := ProductSearchTokens(FoldProductSearchText(query))
	if len(words) == 0 || limit <= 0 {
		return nil, nil
	}
	index, err := s.LoadProductLinkIndex(ctx)
	if err != nil {
		return nil, err
	}
	return index.searchProducts(ctx, words, domain, limit)
}

type productSearchMatch struct {
	row     *searchableProduct
	group   int
	matched int
	brand   bool
}

type productSearchCoverageToken struct {
	word   string
	phrase string
}

// IsProductSearchStopword reports whether a folded word is a catalogue stopword.
func IsProductSearchStopword(word string) bool {
	switch word {
	case "di", "da", "del", "della", "per", "con", "il", "la", "le", "lo", "gli", "un", "una", "e", "ed", "in",
		"the", "of", "for", "and", "with", "a", "an":
		return true
	default:
		return false
	}
}

func coversProductSearchQuery(tokens []productSearchCoverageToken, titleMatches map[string]int, brandPhrase string) bool {
	matchedNonBrand := false
	for _, token := range tokens {
		if strings.Contains(brandPhrase, token.phrase) {
			continue
		}
		if titleMatches[token.word] == 0 {
			return false
		}
		matchedNonBrand = true
	}
	return matchedNonBrand
}

func (index *ProductLinkIndex) searchProducts(ctx context.Context, words []string, domain string, limit int) ([]Product, error) {
	if index.searchOff {
		return nil, ErrProductLinkSearchTooLarge
	}
	phrase := productSearchPhrase(words)
	counts := make(map[string]int, len(words))
	var distinctive []productSearchCoverageToken
	for _, word := range words {
		if counts[word] == 0 && utf8.RuneCountInString(word) >= 2 && !IsProductSearchStopword(word) {
			distinctive = append(distinctive, productSearchCoverageToken{word: word, phrase: " " + word + " "})
		}
		counts[word]++
	}
	used := make(map[string]int)
	best := make([]productSearchMatch, 0, min(limit, len(index.searchRows)))
	ids, err := index.titleCandidates(ctx, counts)
	if err != nil {
		return nil, err
	}
	n := len(ids)
	if ids == nil {
		n = len(index.searchRows)
	}
	for i := range n {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		j := i
		if ids != nil {
			j = ids[i]
		}
		row := &index.searchRows[j]
		if domain != "" && row.product.Domain != domain {
			continue
		}
		match := productSearchMatch{row: row, matched: len(row.title)}
		switch {
		case phrase == row.titlePhrase:
			match.group = 1
		case len(row.title) < 2:
			// A one-word title would match too many queries; it matches only exactly.
			continue
		case strings.Contains(phrase, row.titlePhrase):
			match.group = 2
		default:
			clear(used)
			match.matched = 0
			for _, token := range row.title {
				if used[token] < counts[token] {
					used[token]++
					match.matched++
				}
			}
			if match.matched*2 >= len(row.title) {
				match.group = 3
			} else if match.matched > 0 && len(distinctive) >= 2 && coversProductSearchQuery(distinctive, used, row.brandPhrase) {
				match.group = 4
			} else {
				continue
			}
		}
		match.brand = row.brandPhrase != "" && strings.Contains(phrase, row.brandPhrase)
		rank, _ := slices.BinarySearchFunc(best, match, compareProductSearchMatches)
		if rank < limit {
			best = slices.Insert(best, rank, match)
			best = best[:min(limit, len(best))]
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	out := make([]Product, len(best))
	for i, match := range best {
		out[i] = match.row.product
	}
	return out, nil
}

func compareProductSearchMatches(a, b productSearchMatch) int {
	if a.group != b.group {
		return cmp.Compare(a.group, b.group)
	}
	if a.brand != b.brand {
		if a.brand {
			return -1
		}
		return 1
	}
	return cmp.Or(
		cmp.Compare(b.matched*len(a.row.title), a.matched*len(b.row.title)),
		cmp.Compare(a.row.length, b.row.length),
		cmp.Compare(a.row.product.Store, b.row.product.Store),
		cmp.Compare(a.row.product.ProductID, b.row.product.ProductID),
	)
}

// A title must share at least one token with every accepted query, including
// the brand-coverage tier. A capped accelerator falls back to the full scan.
func titlePostings(ctx context.Context, rows []searchableProduct, budget int) map[string][]int {
	posts := make(map[string][]int)
	for i, row := range rows {
		if ctx.Err() != nil {
			return nil
		}
		for _, token := range row.title {
			bucket := posts[token]
			if len(bucket) == 0 {
				budget -= 112
			}
			if len(bucket) > 0 && bucket[len(bucket)-1] == i {
				continue
			}
			budget -= 16
			if budget < 0 {
				return nil
			}
			posts[token] = append(bucket, i)
		}
	}
	return posts
}

func (index *ProductLinkIndex) titleCandidates(ctx context.Context, counts map[string]int) ([]int, error) {
	// An empty non-nil list means no candidates. Nil selects the scan.
	if index.postings == nil {
		return nil, nil
	}
	ids := []int{}
	for w := range counts {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		bucket := index.postings[w]
		if len(ids)+len(bucket) > len(index.searchRows)/2 {
			return nil, nil
		}
		ids = append(ids, bucket...)
	}
	slices.Sort(ids)
	return slices.Compact(ids), nil
}

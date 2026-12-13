package graph

import (
	"cmp"
	"context"
	"hash/maphash"
	"iter"
	"maps"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/alessiosavi/GoGPUtils/stringutil"
)

func nameSpans(words []string, width int) iter.Seq2[[]string, string] {
	return func(yield func([]string, string) bool) {
		for i := range words {
			key := ""
			for j := i; j < min(i+width, len(words)); j++ {
				if len(key)+len(words[j]) > 128 {
					break
				}
				key += words[j]
				if utf8.RuneCountInString(key) > 32 {
					break
				}
				if !yield(words[i:j+1], key) {
					return
				}
			}
		}
	}
}

// The deletion index is a sorted array of (prefix fingerprint, term ID).
// Collisions only nominate a candidate. The full string must still verify.
type nameIndex struct {
	partial        bool
	estimatedBytes int
	tree           nameTrie

	terms   []nameTerm
	compact map[string]int

	seed    maphash.Seed
	deletes []uint64
}

type nameTerm struct {
	key         string
	postings    []namePosting
	approximate bool
	frequency   int
	last        int
}
type namePosting struct {
	row                  int
	phrase               string
	title, approx, alias bool
}

func (idx *nameIndex) prefixKeys(key string, edits int, visit func(uint64)) {
	r := []rune(key)
	r = r[:min(len(r), 7)]
	hash := func(s []rune) { visit(maphash.String(idx.seed, string(s)) << 32) }
	hash(r)
	for i := range r {
		var buf [7]rune
		shorter := append(append(buf[:0], r[:i]...), r[i+1:]...)
		hash(shorter)
		if edits == 2 {
			for j := i; j < len(shorter); j++ {
				var pair [7]rune
				hash(append(append(pair[:0], shorter[:j]...), shorter[j+1:]...))
			}
		}
	}
}

type namedFields struct {
	domain             string
	primary, secondary []string
	aliases            [][]string
}

func buildNameIndexes(ctx context.Context, rows []searchableProduct, trie bool, budget int) map[string]*nameIndex {
	return indexNames(ctx, len(rows), func(i int) namedFields {
		row := rows[i]
		return namedFields{row.product.Domain, row.title, strings.Fields(row.brandPhrase), row.aliases}
	}, trie, budget)
}

// Admit the smallest domains first. An oversized partition cannot evict
// another domain. Try the two-word spans used for edits before
// falling back to individual observed words under pressure.
func indexNames(ctx context.Context, count int, get func(int) namedFields, trie bool, budget int) map[string]*nameIndex {
	groups := map[string][]int{}
	for i := range count {
		if ctx.Err() != nil {
			return nil
		}
		d := get(i).domain
		groups[d] = append(groups[d], i)
	}
	domains := slices.Sorted(maps.Keys(groups))
	slices.SortStableFunc(domains, func(a, b string) int { return cmp.Compare(len(groups[a]), len(groups[b])) })
	indexes := map[string]*nameIndex{}
	for _, d := range domains {
		for _, width := range []int{4, 2, 1} {
			idx, left := indexPartition(ctx, groups[d], get, trie, budget, width)
			if idx != nil {
				idx.partial = width < 4
				indexes[d] = idx
				budget = left
				break
			}
			if ctx.Err() != nil {
				return nil
			}
		}
		if indexes[d] == nil {
			if len(domains) == 1 {
				return nil
			}
			indexes[d] = nil
		}
	}
	return indexes
}
func indexPartition(ctx context.Context, ids []int, get func(int) namedFields, trie bool, budget, maxWidth int) (*nameIndex, int) {
	initial := budget
	budget -= 512
	idx := &nameIndex{compact: map[string]int{}, seed: maphash.MakeSeed()}
	// Count rows before admitting postings. A high-frequency term remains
	// visible for exact competition, but its first 30 rows must not consume
	// the budget for other names even temporarily.
	for _, postings := range []bool{false, true} {
		for _, i := range ids {
			if ctx.Err() != nil {
				return nil, 0
			}
			row := get(i)
			for field, words := range append([][]string{row.primary, row.secondary}, row.aliases...) {
				width := maxWidth
				if field == 1 {
					width = min(width, 2)
				}
				for span, key := range nameSpans(words, width) {
					if ctx.Err() != nil {
						return nil, 0
					}
					id, ok := idx.compact[key]
					if !postings {
						if !ok {
							if utf8.RuneCountInString(key) < 3 || !strings.ContainsFunc(key, unicode.IsLetter) {
								continue
							}
							budget -= 208 + len(key)
							if budget < 0 {
								return nil, 0
							}
							id = len(idx.terms)
							idx.compact[key] = id
							idx.terms = append(idx.terms, nameTerm{key: key, last: -1})
						}
						t := &idx.terms[id]
						if t.last != i {
							t.last = i
							t.frequency++
						}
						continue
					}
					if !ok || idx.terms[id].frequency > 30 {
						continue
					}
					budget -= 80 + len(key)
					if budget < 0 {
						return nil, 0
					}
					t := &idx.terms[id]
					approx := len(span) <= 2 && utf8.RuneCountInString(key) >= 4
					t.approximate = t.approximate || approx
					t.postings = append(t.postings, namePosting{i, strings.Join(span, " "), field != 1, approx, field >= 2})
				}
			}
		}
	}
	{
		count := 0
		for _, t := range idx.terms {
			if t.approximate && len(t.postings) > 0 {
				count++
			}
		}
		if !trie {
			budget -= count * 29 * 8
		}
		if budget < 0 {
			return nil, 0
		}
		if !trie {
			idx.deletes = make([]uint64, 0, count*29)
		}
		for id, t := range idx.terms {
			if ctx.Err() != nil {
				return nil, 0
			}
			if !t.approximate || len(t.postings) == 0 {
				continue
			}
			if trie {
				before := cap(idx.tree)
				idx.tree.insert(t.key, id)
				budget -= 16 * (cap(idx.tree) - before)
				if budget < 0 {
					return nil, 0
				}
			} else {
				idx.prefixKeys(t.key, 2, func(h uint64) { idx.deletes = append(idx.deletes, h|uint64(id)) })
			}
		}
		slices.Sort(idx.deletes)
		idx.deletes = slices.Compact(idx.deletes)
	}
	idx.estimatedBytes = initial - budget
	return idx, budget
}

type nameMatch struct {
	row, rank, frequency int
	reason, span         string
	ambiguous            bool
}

func (a nameMatch) compare(b nameMatch) int {
	return cmp.Or(cmp.Compare(b.rank, a.rank), cmp.Compare(a.frequency, b.frequency), cmp.Compare(a.span, b.span), cmp.Compare(a.reason, b.reason))
}
func nameDigits(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsNumber(r) {
			return r
		}
		return -1
	}, s)
}

func (idx *nameIndex) match(ctx context.Context, words []string, hits map[int]nameMatch, remaining *int) bool {
	for span, key := range nameSpans(words, 4) {
		n := utf8.RuneCountInString(key)
		if n < 3 {
			continue
		}
		if ctx.Err() != nil || *remaining <= 0 {
			return false
		}
		phrase := strings.Join(span, " ")
		add := func(t nameTerm, match string, rank int) {
			for _, p := range t.postings {
				if match == "separator" {
					if !p.title || phrase == p.phrase && !p.alias {
						continue
					}
				} else if !p.approx {
					continue
				}
				hit := nameMatch{p.row, rank, t.frequency, match, phrase, true}
				if old, ok := hits[p.row]; !ok || hit.compare(old) < 0 {
					hits[p.row] = hit
				}
			}
		}
		if id, ok := idx.compact[key]; ok {
			add(idx.terms[id], "separator", 3)
		}
		if n < 5 || len(span) > 2 {
			continue
		}
		distance := 1
		if n >= 8 {
			distance = 2
		}
		digits := nameDigits(key)
		if len(idx.tree) > 0 {
			if !idx.tree.walk(ctx, key, distance, func(id, d int) bool {
				*remaining--
				t := idx.terms[id]
				if d > 0 && digits == nameDigits(t.key) {
					add(t, "edit", 3-d)
				}
				return *remaining > 0
			}) {
				return false
			}
			continue
		}
		checked := map[int]bool{}
		verify := func(id int) {
			if *remaining <= 0 || ctx.Err() != nil {
				return
			}
			*remaining--
			term := idx.terms[id]
			if key == term.key || digits != nameDigits(term.key) {
				return
			}
			if checked[id] {
				return
			}
			checked[id] = true
			if d := stringutil.DamerauLevenshteinDistance(key, term.key); d <= distance {
				add(term, "edit", 3-d)
			}
		}
		idx.prefixKeys(key, distance, func(h uint64) {
			pos, _ := slices.BinarySearch(idx.deletes, h)
			for _, v := range idx.deletes[pos:] {
				if v>>32 != h>>32 || *remaining <= 0 || ctx.Err() != nil {
					break
				}
				verify(int(uint32(v)))
			}
		})
	}
	return *remaining > 0 && ctx.Err() == nil
}

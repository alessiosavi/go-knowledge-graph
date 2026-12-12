package graph

import (
	"bufio"
	"cmp"
	"context"
	"errors"
	"fmt"
	"hash/maphash"
	"iter"
	"os"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/alessiosavi/GoGPUtils/stringutil"
)

// A lexicon is local to the process. No requests, catalogue terms or
// dictionaries leave it. Never silently enable edits with an empty word list.
type nameVocabulary struct {
	words   map[string]bool
	italian bool
}

func loadNameVocabulary(paths, locale string) (*nameVocabulary, error) {
	if strings.TrimSpace(paths) == "" {
		return nil, nil
	}
	v := &nameVocabulary{words: make(map[string]bool), italian: locale == "it"}
	remaining := 24 << 20
	for _, path := range strings.Split(paths, ",") {
		f, err := os.Open(strings.TrimSpace(path))
		if err != nil {
			return nil, err
		}
		scan := bufio.NewScanner(f)
		for scan.Scan() {
			remaining -= len(scan.Bytes()) + 1
			if remaining < 0 || len(v.words) >= 1200000 {
				f.Close()
				return nil, errors.New("name word lists exceed 24 MiB or 1.2 million words")
			}
			for w := range strings.FieldsSeq(scan.Text()) {
				v.words[FoldProductSearchText(w)] = true
				break
			}
		}
		if err := errors.Join(scan.Err(), f.Close()); err != nil {
			return nil, err
		}
	}
	if len(v.words) == 0 {
		return nil, fmt.Errorf("empty name word lists")
	}
	return v, nil
}

func (v *nameVocabulary) ordinary(w string) bool {
	return IsProductSearchStopword(w) || v != nil && v.words[w]
}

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
	lex     *nameVocabulary
	vocab   map[string]bool
	terms   []nameTerm
	compact map[string]int
	sounds  map[string][]int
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
	row           int
	phrase        string
	title, approx bool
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

var italianSounds = strings.NewReplacer("ph", "f", "th", "t", "ck", "c", "qu", "cu", "k", "c", "y", "i", "w", "v", "x", "s", "h", "")

func italianSound(key string) string {
	var r []rune
	for _, c := range italianSounds.Replace(key) {
		if len(r) == 0 || r[len(r)-1] != c || !unicode.IsLetter(c) {
			r = append(r, c)
		}
	}
	if len(r) > 0 && strings.ContainsRune("aeiou", r[len(r)-1]) {
		r = r[:len(r)-1]
	}
	return string(r)
}

type namedFields struct {
	domain             string
	primary, secondary []string
}

func buildNameIndexes(ctx context.Context, rows []searchableProduct, lex *nameVocabulary, budget int) map[string]*nameIndex {
	return indexNames(ctx, len(rows), func(i int) namedFields {
		row := rows[i]
		return namedFields{row.product.Domain, row.title, strings.Fields(row.brandPhrase)}
	}, lex, budget)
}

// Keep a separate vocabulary per domain. The budget covers postings,
// dictionary entries and deletion keys. If exceeded, exact reads still work.
func indexNames(ctx context.Context, count int, get func(int) namedFields, lex *nameVocabulary, budget int) map[string]*nameIndex {
	indexes := map[string]*nameIndex{}
	for i := range count {
		row := get(i)
		if ctx.Err() != nil {
			return nil
		}
		domain := row.domain
		idx := indexes[domain]
		if idx == nil {
			budget -= 512
			idx = &nameIndex{lex: lex, vocab: map[string]bool{}, compact: map[string]int{}, sounds: map[string][]int{}, seed: maphash.MakeSeed()}
			indexes[domain] = idx
		}
		for field, words := range [][]string{row.primary, row.secondary} {
			for _, w := range words {
				if !idx.vocab[w] {
					budget -= 72
					idx.vocab[w] = true
				}
			}
			for span, key := range nameSpans(words, 4-field*2) {
				if budget < 0 || ctx.Err() != nil {
					return nil
				}
				if utf8.RuneCountInString(key) < 3 || !slices.ContainsFunc(span, func(w string) bool {
					return utf8.RuneCountInString(w) >= 3 && strings.ContainsFunc(w, unicode.IsLetter) && !lex.ordinary(w)
				}) {
					continue
				}
				id, ok := idx.compact[key]
				if !ok {
					budget -= 208 + len(key)
					id = len(idx.terms)
					idx.compact[key] = id
					idx.terms = append(idx.terms, nameTerm{key: key, last: -1})
				}
				t := &idx.terms[id]
				if t.last != i {
					t.last = i
					t.frequency++
				}
				if t.frequency > 30 {
					t.postings = nil
					continue
				}
				approx := lex != nil && len(span) <= 2
				t.approximate = t.approximate || approx
				budget -= 80 + len(key)
				t.postings = append(t.postings, namePosting{i, strings.Join(span, " "), field == 0, approx})
			}
		}
	}
	for _, idx := range indexes {
		count := 0
		for _, t := range idx.terms {
			if t.approximate && len(t.postings) > 0 {
				count++
			}
		}
		budget -= count * (29*8 + 104)
		if budget < 0 {
			return nil
		}
		idx.deletes = make([]uint64, 0, count*29)
		for id, t := range idx.terms {
			if ctx.Err() != nil {
				return nil
			}
			if !t.approximate || len(t.postings) == 0 {
				continue
			}
			idx.prefixKeys(t.key, 2, func(h uint64) { idx.deletes = append(idx.deletes, h|uint64(id)) })
			if lex.italian {
				s := italianSound(t.key)
				idx.sounds[s] = append(idx.sounds[s], id)
			}
		}
		slices.Sort(idx.deletes)
		idx.deletes = slices.Compact(idx.deletes)
	}
	return indexes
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
		if n < 5 {
			continue
		}
		if ctx.Err() != nil || *remaining <= 0 {
			return false
		}
		phrase := strings.Join(span, " ")
		ordinary := idx.lex == nil || !slices.ContainsFunc(span, func(w string) bool { return !idx.lex.ordinary(w) })
		add := func(t nameTerm, match string, rank int) {
			for _, p := range t.postings {
				if match == "separator" {
					if !p.title || phrase == p.phrase {
						continue
					}
				} else if !p.approx {
					continue
				}
				hit := nameMatch{p.row, rank, t.frequency, match, phrase, ordinary}
				if old, ok := hits[p.row]; !ok || hit.compare(old) < 0 {
					hits[p.row] = hit
				}
			}
		}
		if id, ok := idx.compact[key]; ok {
			add(idx.terms[id], "separator", 3)
		}
		if len(span) > 2 || idx.lex == nil || !slices.ContainsFunc(span, func(w string) bool { return !idx.vocab[w] && !idx.lex.ordinary(w) }) {
			continue
		}
		distance := 1
		if n >= 8 {
			distance = 2
		}
		digits := nameDigits(key)
		checked := map[int]bool{}
		verify := func(id int, phonetic bool) {
			if *remaining <= 0 || ctx.Err() != nil {
				return
			}
			*remaining--
			term := idx.terms[id]
			if key == term.key || digits != nameDigits(term.key) {
				return
			}
			if phonetic {
				add(term, "phonetic", 1)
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
		if len(span) == 1 && idx.lex.italian {
			for _, id := range idx.sounds[italianSound(key)] {
				verify(id, true)
				if *remaining <= 0 {
					return false
				}
			}
		}
		idx.prefixKeys(key, distance, func(h uint64) {
			pos, _ := slices.BinarySearch(idx.deletes, h)
			for _, v := range idx.deletes[pos:] {
				if v>>32 != h>>32 || *remaining <= 0 || ctx.Err() != nil {
					break
				}
				verify(int(uint32(v)), false)
			}
		})
	}
	return *remaining > 0 && ctx.Err() == nil
}

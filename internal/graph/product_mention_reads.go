package graph

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/neo4j/neo4j-go-driver/v6/neo4j"

	"github.com/alessiosavi/go-knowledge-graph/internal/domain"
)

const (
	DefaultMentionsLimit = 5
	MaxMentionsLimit     = 20

	mentionRawLimit      = 1000
	mentionEligibleLimit = 200
	mentionByteBudget    = 2 << 20
	mentionKeyLimit      = 64
	mentionTermLimit     = 512
	mentionQueryBytes    = 16 << 10
	mentionTokenBytes    = 40 // Memgraph text indexes drop tokens of this length or longer.
)

const (
	MentionsIndexTooLarge     = "index_too_large"
	MentionsIndexUnavailable  = "index_unavailable"
	MentionsSearchUnavailable = "search_unavailable"
)

// ValidMentionsLimit checks an explicitly supplied display limit.
func ValidMentionsLimit(limit int) bool { return limit >= 1 && limit <= MaxMentionsLimit }

type ProductMentionFieldMatch struct {
	Feature string `json:"feature"`
	Value   string `json:"value"`
}

type ProductMentionEntry struct {
	Key       string
	Span      [2]int
	Feature   string
	ValueFold string
}

type ProductChunkMention struct {
	DocID     string                     `json:"doc_id"`
	ChunkID   string                     `json:"chunk_id"`
	Seq       int                        `json:"seq"`
	DocTitle  string                     `json:"doc_title"`
	DocSource string                     `json:"doc_source"`
	Domain    string                     `json:"domain"`
	Excerpt   string                     `json:"excerpt"`
	Matched   []ProductMentionFieldMatch `json:"matched"`
	Entries   []ProductMentionEntry      `json:"-"`

	DocumentDate       *time.Time `json:"document_date,omitempty"`
	DocumentDateSource *string    `json:"document_date_source,omitempty"`
}

type ProductMentionFields struct {
	Mentions        []ProductChunkMention `json:"mentions"`
	MentionsTotal   int                   `json:"mentions_total"`
	MentionsKeys    int                   `json:"mentions_keys"`
	MentionsPartial bool                  `json:"mentions_partial"`
}

type ProductDetailWithMentions struct {
	ProductDetail
	*ProductMentionFields
	MentionsError string `json:"mentions_error,omitempty"`
}

// LimitMentions caps the display without changing the number of checked hits.
// A zero limit denotes an omitted input.
func (out *ProductDetailWithMentions) LimitMentions(limit int) {
	if out.ProductMentionFields == nil {
		return
	}
	if limit == 0 {
		limit = DefaultMentionsLimit
	}
	out.Mentions = out.Mentions[:min(limit, len(out.Mentions))]
}

// ProductMentionRead records the work performed by the shared read.
type ProductMentionRead struct {
	IndexLoad         time.Duration // token read and any wait for an index build
	SearchMatch       time.Duration
	RawSaturated      bool
	EligibleSaturated bool
	DroppedKeys       int
}

// GetProductWithMentions reads the product, then checks the global identifier index,
// then candidate chunks, in separate snapshots. Matches use the full chunk
// text with the captured index. The caller may cap the displayed mentions.
func (s *Store) GetProductWithMentions(ctx context.Context, lookup ProductLookup) (out ProductDetailWithMentions, read ProductMentionRead, err error) {
	out.ProductDetail, err = s.GetProduct(ctx, lookup)
	if err != nil {
		return out, read, err
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	start := time.Now()
	index, err := s.LoadProductMentionIndex(ctx)
	read.IndexLoad = time.Since(start)
	if err != nil {
		out.MentionsError = MentionsIndexUnavailable
		if errors.Is(err, ErrProductMentionIndexTooLarge) {
			out.MentionsError = MentionsIndexTooLarge
		}
		slog.WarnContext(ctx, "load product mention index", "product", out.ID, "error", err)
		return out, read, nil
	}

	start = time.Now()
	defer func() { read.SearchMatch = time.Since(start) }()
	query := index.buildMentionQuery(out.ID, lookup.Domain)
	read.DroppedKeys = query.droppedKeys
	fields := &ProductMentionFields{Mentions: []ProductChunkMention{}, MentionsKeys: query.keys, MentionsPartial: query.partial}
	if len(query.batches) != 0 {
		var candidates mentionCandidates
		candidates, err = s.productMentionCandidates(ctx, query.batches, lookup.Domain)
		if err == nil {
			read.RawSaturated, read.EligibleSaturated = candidates.rawSaturated, candidates.eligibleSaturated
			fields.MentionsPartial = fields.MentionsPartial || candidates.rawSaturated || candidates.eligibleSaturated || candidates.byteLimited
			fields.Mentions, err = matchProductMentionCandidates(ctx, index, out.ID, candidates.rows)
			fields.MentionsTotal = len(fields.Mentions)
		}
	}
	if err == nil {
		err = ctx.Err()
	}
	if err != nil {
		out.MentionsError = MentionsSearchUnavailable
		slog.WarnContext(ctx, "search product mentions", "product", out.ID, "error", err)
		return out, read, nil
	}
	out.ProductMentionFields = fields
	return out, read, nil
}

// KeyedProducts gives the number of globally unambiguous keys per graph
// product ID, including products with no matching passages.
func (index *ProductMentionIndex) KeyedProducts() map[string]int {
	counts := make(map[string]int)
	for _, key := range index.keys {
		counts[key.product.ID]++
	}
	return counts
}

type mentionQuery struct {
	batches     []string
	keys        int
	partial     bool
	droppedKeys int
}

type mentionClause struct {
	text  string
	terms int
}

const mentionClauseJoin = " OR "

func (index *ProductMentionIndex) buildMentionQuery(productID, scope string) mentionQuery {
	var keys []string
	var hasVariantSKU bool
	for key, entry := range index.keys {
		if entry.product.ID == productID {
			keys = append(keys, key)
			hasVariantSKU = hasVariantSKU || slices.ContainsFunc(entry.evidence, func(e ProductMentionEvidence) bool {
				return e.Feature == ProductMentionVariantSKU
			})
		}
	}
	slices.Sort(keys)
	prefix, suffix, scopeTerms := "", "", 0
	if scope != "" {
		prefix, suffix, scopeTerms = `data.domain_tok:"`+domain.DomainToken(scope)+`" AND (`, ")", 1
	}
	var out mentionQuery
	if hasVariantSKU {
		out = index.buildVariantMentionQuery(keys, prefix, suffix, scopeTerms)
	} else {
		out = index.buildLegacyMentionQuery(keys, prefix, suffix, scopeTerms)
	}
	out.droppedKeys = len(keys) - out.keys
	return out
}

// Keep the single-query policy and the all-or-nothing clause set per key
// for owners whose indexed evidence comes entirely from released attributes.
func (index *ProductMentionIndex) buildLegacyMentionQuery(keys []string, prefix, suffix string, terms int) mentionQuery {
	var out mentionQuery
	queryBytes := len(prefix) + len(suffix)
	var emitted []string
	seen := make(map[string]bool)
	for i, key := range keys {
		if i == mentionKeyLimit {
			out.partial = true
			break
		}
		clauses, dropped := mentionKeyClauses(key, index.keys[key].evidence)
		out.partial = out.partial || dropped
		nextBytes, nextTerms := queryBytes, terms
		var added []string
		for _, clause := range clauses {
			if seen[clause.text] {
				continue
			}
			if len(emitted)+len(added) > 0 {
				nextBytes += len(mentionClauseJoin)
			}
			nextBytes += len(clause.text)
			nextTerms += clause.terms
			added = append(added, clause.text)
		}
		if len(added) == 0 {
			continue
		}
		if nextBytes > mentionQueryBytes || nextTerms > mentionTermLimit {
			out.partial = true
			break
		}
		out.keys++
		queryBytes, terms = nextBytes, nextTerms
		for _, clause := range added {
			seen[clause] = true
		}
		emitted = append(emitted, added...)
	}
	if len(emitted) != 0 {
		out.batches = []string{prefix + strings.Join(emitted, mentionClauseJoin) + suffix}
	}
	return out
}

func (index *ProductMentionIndex) buildVariantMentionQuery(keys []string, prefix, suffix string, scopeTerms int) mentionQuery {
	var out mentionQuery
	scopeBytes := len(prefix) + len(suffix)
	queryBytes, terms := scopeBytes, scopeTerms
	var emitted []string
	seen := make(map[string]bool)
	flush := func() {
		if len(emitted) > 0 {
			out.batches = append(out.batches, prefix+strings.Join(emitted, mentionClauseJoin)+suffix)
			emitted = emitted[:0]
			queryBytes, terms = scopeBytes, scopeTerms
		}
	}
	for i, key := range keys {
		if i%mentionKeyLimit == 0 {
			flush()
		}
		// The joined term comes first. Subsequent separator aliases may
		// span batches without causing that term or the key count to be lost.
		clauses, dropped := mentionKeyClauses(key, index.keys[key].evidence)
		out.partial = out.partial || dropped
		keyEmitted := false
		for _, clause := range clauses {
			if seen[clause.text] {
				continue
			}
			if scopeBytes+len(clause.text) > mentionQueryBytes || scopeTerms+clause.terms > mentionTermLimit {
				out.partial = true
				continue
			}
			if len(emitted) > 0 && (queryBytes+len(mentionClauseJoin)+len(clause.text) > mentionQueryBytes || terms+clause.terms > mentionTermLimit) {
				flush()
			}
			if len(emitted) > 0 {
				queryBytes += len(mentionClauseJoin)
			}
			queryBytes += len(clause.text)
			terms += clause.terms
			emitted = append(emitted, clause.text)
			seen[clause.text] = true
			keyEmitted = true
		}
		if keyEmitted {
			out.keys++
		}
	}
	flush()
	return out
}

func mentionKeyClauses(key string, evidence []ProductMentionEvidence) ([]mentionClause, bool) {
	if strings.ContainsFunc(key, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsMark(r) && !unicode.IsNumber(r)
	}) {
		return nil, true
	}
	var clauses []mentionClause
	dropped := !validMentionTerm(key)
	if !dropped {
		clauses = append(clauses, mentionClause{mentionTerm(key), 1})
	}
	seen := make(map[string]bool)
	for _, observation := range evidence {
		runs := strings.FieldsFunc(observation.ValueFold, func(r rune) bool {
			return !unicode.IsLetter(r) && !unicode.IsMark(r) && !unicode.IsNumber(r)
		})
		if slices.ContainsFunc(runs, func(run string) bool { return !validMentionTerm(run) }) {
			dropped = true
			continue
		}
		if len(runs) < 2 {
			continue
		}
		for i, run := range runs {
			runs[i] = mentionTerm(run)
		}
		clause := "(" + strings.Join(runs, " AND ") + ")"
		if !seen[clause] {
			seen[clause] = true
			clauses = append(clauses, mentionClause{clause, len(runs)})
		}
	}
	return clauses, dropped
}

func validMentionTerm(term string) bool {
	return len(term) != 0 && len(term) < mentionTokenBytes && !strings.ContainsFunc(term, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9')
	})
}

func mentionTerm(term string) string { return `data.text:"` + term + `"` }

type mentionCandidate struct {
	ProductChunkMention
	chars int
	score float64
	text  string
}

type mentionCandidates struct {
	rows                                         []mentionCandidate
	rawSaturated, eligibleSaturated, byteLimited bool
}

// Keep one null candidate when no hit matches an eligible document so even
// a completely filtered search can report the pre-filter count.
var mentionCandidateQuery = fmt.Sprintf(`
CALL text_search.search('chunk_text_v2', $q, {limit: %d}) YIELD node, score
WITH collect({node: node, score: score}) AS raw
WITH raw, size(raw) AS raw_n
UNWIND CASE WHEN raw_n = 0 THEN [{node: null, score: null}] ELSE raw END AS hit
WITH raw_n, hit.node AS node, hit.score AS score
OPTIONAL MATCH (d:Document {id: node.doc_id})-[:HAS_CHUNK]->(node)
WHERE d.status = 'done' AND ($domain = '' OR d.domain = $domain)
WITH DISTINCT raw_n, d, CASE WHEN d IS NULL THEN null ELSE node END AS ch,
     CASE WHEN d IS NULL THEN null ELSE score END AS score
ORDER BY CASE WHEN d IS NULL THEN 1 ELSE 0 END, score DESC, ch.id
LIMIT %d
RETURN raw_n, score, ch.id AS id, ch.seq AS seq, size(ch.text) AS chars, d.id AS doc_id,
       d.title AS doc_title, d.source AS doc_source, d.domain AS domain, `+documentDateColumns("d"), mentionRawLimit, mentionEligibleLimit+1)

func (s *Store) productMentionCandidates(ctx context.Context, queries []string, scope string) (out mentionCandidates, err error) {
	err = s.runReadTx(ctx, func(tx neo4j.ManagedTransaction) error {
		out = mentionCandidates{}
		for _, query := range queries {
			rows, err := txRows(ctx, tx, mentionCandidateQuery, map[string]any{"q": query, "domain": scope})
			if err != nil {
				return err
			}
			if len(queries) == 1 {
				// Preserve the database's ordered candidate stream for a
				// single query, including the legacy saturation calculation.
				out.appendRows(rows)
				out.eligibleSaturated = len(out.rows) > mentionEligibleLimit
				out.rows = out.rows[:min(mentionEligibleLimit, len(out.rows))]
			} else {
				out.merge(rows)
			}
		}
		out.rows, out.byteLimited = selectMentionCandidates(out.rows)
		return txFetchMentionText(ctx, tx, out.rows)
	})
	return out, err
}

func (out *mentionCandidates) appendRows(rows []*neo4j.Record) {
	for _, row := range rows {
		out.rawSaturated = out.rawSaturated || getInt(row, "raw_n") >= mentionRawLimit
		id := getString(row, "id")
		if id == "" {
			continue
		}
		date, origin := recordDocumentDate(row)
		out.rows = append(out.rows, mentionCandidate{
			ProductChunkMention: ProductChunkMention{
				ChunkID: id, Seq: getInt(row, "seq"), DocID: getString(row, "doc_id"),
				DocTitle: getString(row, "doc_title"), DocSource: getString(row, "doc_source"), Domain: getString(row, "domain"),
				DocumentDate: date, DocumentDateSource: origin,
			},
			chars: getInt(row, "chars"), score: getFloat(row, "score"),
		})
	}
}

func (out *mentionCandidates) merge(rows []*neo4j.Record) {
	out.appendRows(rows)
	// Keep each chunk's best score across batches and apply the eligible cap
	// to the merged list before fetching any full chunk text.
	slices.SortFunc(out.rows, func(a, b mentionCandidate) int {
		return cmp.Or(cmp.Compare(b.score, a.score), cmp.Compare(a.ChunkID, b.ChunkID))
	})
	seen := make(map[string]bool, min(mentionEligibleLimit, len(out.rows)))
	n := 0
	for _, row := range out.rows {
		if seen[row.ChunkID] {
			continue
		}
		if n == mentionEligibleLimit {
			out.eligibleSaturated = true
			break
		}
		seen[row.ChunkID] = true
		out.rows[n] = row
		n++
	}
	clear(out.rows[n:])
	out.rows = out.rows[:n]
}

func selectMentionCandidates(rows []mentionCandidate) ([]mentionCandidate, bool) {
	// Memgraph size(text) counts Unicode characters. Charge four bytes
	// each, so the second statement can never fetch over the byte budget.
	const charBudget = mentionByteBudget / 4
	remaining := charBudget
	var selected []mentionCandidate
	partial := false
	for _, row := range rows {
		if row.chars > charBudget {
			partial = true
			continue
		}
		if row.chars > remaining {
			return selected, true
		}
		remaining -= row.chars
		selected = append(selected, row)
	}
	return selected, partial
}

func txFetchMentionText(ctx context.Context, tx neo4j.ManagedTransaction, rows []mentionCandidate) error {
	ids := make([]string, len(rows))
	positions := make(map[string]int, len(rows))
	for i, row := range rows {
		ids[i] = row.ChunkID
		positions[row.ChunkID] = i
	}
	texts, err := txRows(ctx, tx, `
UNWIND $ids AS id
MATCH (ch:Chunk {id: id})
RETURN id, ch.text AS text`, map[string]any{"ids": ids})
	if err != nil {
		return err
	}
	for _, row := range texts {
		rows[positions[getString(row, "id")]].text = getString(row, "text")
	}
	return nil
}

func matchProductMentionCandidates(ctx context.Context, index *ProductMentionIndex, productID string, rows []mentionCandidate) ([]ProductChunkMention, error) {
	mentions := make([]ProductChunkMention, 0, len(rows))
	for _, row := range rows {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		out := row.ProductChunkMention
		evidence := make(map[ProductMentionFieldMatch]struct{})
		for _, match := range index.Match(row.text) {
			if match.Product.ID != productID {
				continue
			}
			if len(out.Entries) == 0 {
				out.Excerpt = mentionExcerpt(row.text, match.Span[0])
			}
			for _, item := range match.Evidence {
				evidence[ProductMentionFieldMatch{Feature: item.Feature, Value: item.ValueFold}] = struct{}{}
				out.Entries = append(out.Entries, ProductMentionEntry{
					Key: match.Key, Span: match.Span, Feature: item.Feature, ValueFold: item.ValueFold,
				})
			}
		}
		if len(out.Entries) == 0 {
			continue
		}
		for item := range evidence {
			out.Matched = append(out.Matched, item)
		}
		slices.SortFunc(out.Matched, func(a, b ProductMentionFieldMatch) int {
			return cmp.Or(cmp.Compare(a.Feature, b.Feature), cmp.Compare(a.Value, b.Value))
		})
		out.Matched = out.Matched[:min(8, len(out.Matched))]
		mentions = append(mentions, out)
	}
	slices.SortFunc(mentions, func(a, b ProductChunkMention) int {
		return cmp.Or(cmp.Compare(a.DocSource, b.DocSource), cmp.Compare(a.DocID, b.DocID),
			cmp.Compare(a.Seq, b.Seq), cmp.Compare(a.ChunkID, b.ChunkID))
	})
	return mentions, nil
}

func mentionExcerpt(text string, matchStart int) string {
	start := max(0, matchStart-96)
	for !utf8.RuneStart(text[start]) {
		start++
	}
	end := min(len(text), start+300)
	for end < len(text) && !utf8.RuneStart(text[end]) {
		end--
	}
	return text[start:end]
}

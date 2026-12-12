// Package search implements the text read paths: search over entities and
// chunks with optional vector legs and within-kind rank fusion. Traversal
// lives in the graph store (graph.Store.Traverse).
package search

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/alessiosavi/go-knowledge-graph/internal/argerr"
	"github.com/alessiosavi/go-knowledge-graph/internal/graph"
	"golang.org/x/sync/errgroup"
)

// QueryEmbedder embeds a query text (structurally satisfied by the embed
// providers); nil means text-only search.
type QueryEmbedder interface {
	EmbedQuery(ctx context.Context, text string) ([]float64, error)
}

// Store provides the text, vector and batched entity lookups used by search.
type Store interface {
	EntityTextSearchIn(ctx context.Context, q string, scope graph.Scope, limit int) ([]graph.EntitySearchRow, error)
	ChunkTextSearchInWindow(ctx context.Context, q string, scope graph.Scope, limit int, window graph.DateWindow) ([]graph.ChunkSearchRow, error)
	EntityVectorSearch(ctx context.Context, vec []float64, limit int) ([]string, error)
	EntitySearchRowsByID(ctx context.Context, ids []string) ([]graph.EntitySearchRow, error)
}

// Hit is one search result.
type Hit struct {
	Domain  string
	Kind    string // entity | chunk
	ID      string
	DocID   string // chunk hits only: the owning document id
	Title   string
	Score   float64
	Snippet string

	DocumentDate       *time.Time `json:"document_date,omitempty"`
	DocumentDateSource *string    `json:"document_date_source,omitempty"`

	verifiedName   bool
	mentions       int
	Direct         bool        `json:"-"`
	Provenance     *Provenance `json:"-"`
	tier, coverage int
	repeated       bool
}

const rrfK = 60

// RRF is the reciprocal rank fusion weight of a rank (0-based).
func RRF(rank int) float64 {
	return 1.0 / (rrfK + float64(rank))
}

// FuseRanks merges per-leg ordered id lists into fused scores (duplicate
// ids within one leg count once, at their first rank).
func FuseRanks(legs [][]string) map[string]float64 {
	out := make(map[string]float64)
	for _, leg := range legs {
		seen := make(map[string]bool, len(leg))
		rank := 0
		for _, id := range leg {
			if seen[id] {
				continue
			}
			seen[id] = true
			out[id] += RRF(rank)
			rank++
		}
	}
	return out
}

type options struct {
	scope          graph.Scope
	window         graph.DateWindow
	observeLeg     func(string, int)
	legOverrides   map[string]bool
	contextual     bool
	entityLimit    int
	reservePassage bool
	observePassage func(Hit)
}

// Option configures a search.
type Option func(*options)

// InScope restricts both text and vector hits to a resolved scope.
func InScope(scope graph.Scope) Option { return func(o *options) { o.scope = scope } }

// InDateWindow restricts chunk hits by effective document date.
func InDateWindow(w graph.DateWindow) Option { return func(o *options) { o.window = w } }

// ObserveLegs reports each index read and the number of hits it contributes
// before fusion. An attempted index read that fails contributes zero.
func ObserveLegs(observe func(string, int)) Option {
	return func(o *options) { o.observeLeg = observe }
}

// WithEvalLegOverrides carries eval-only read settings for optional search legs.
func WithEvalLegOverrides(overrides map[string]bool) Option {
	overrides = maps.Clone(overrides)
	return func(o *options) { o.legOverrides = overrides }
}

func (o options) recordLeg(leg string, hits int) {
	if o.observeLeg != nil {
		o.observeLeg(leg, hits)
	}
}

// ReservePassage requests evidence in mixed results and optionally exposes the
// top fused passage to callers combining search with another result kind.
func ReservePassage(observe func(Hit)) Option {
	return func(o *options) { o.reservePassage, o.observePassage = true, observe }
}

// Query searches entities, chunks or both. Each kind fuses its own ranked lists.
func Query(ctx context.Context, st Store, emb QueryEmbedder, q, kind string, limit int, opts ...Option) ([]Hit, error) {
	opt := options{}
	for _, apply := range opts {
		apply(&opt)
	}
	if !opt.scope.All() && !graph.ValidDomain(opt.scope.Root) {
		return nil, argerr.Errorf("search: invalid domain slug %q", opt.scope.Root)
	}
	if strings.TrimSpace(q) == "" {
		return nil, argerr.New("search: empty query")
	}
	switch kind {
	case "entity", "chunk", "auto":
	default:
		return nil, argerr.Errorf("search: kind %q not in entity|chunk|auto", kind)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(graph.TextQueryWords(q)) == 0 {
		return []Hit{}, nil
	}
	if limit <= 0 {
		limit = 20
	}

	// A shared embedding can overlap lexical reads when entity eligibility
	// needs no database probe.
	if future, ok := emb.(*QueryEmbedding); ok && kind != "chunk" {
		if _, needsProbe := st.(entityVectorReadiness); !needsProbe {
			future.start()
		}
	}

	// Complete required reads before optional probes compete for connections.
	var chunkRows []graph.ChunkSearchRow
	var entityRows []graph.EntitySearchRow
	readChunks := func(c context.Context) error {
		var err error
		chunkRows, err = st.ChunkTextSearchInWindow(c, q, opt.scope, limit, opt.window)
		if err != nil {
			chunkRows = nil
			return fmt.Errorf("search: chunk text leg: %w", err)
		}
		return nil
	}
	readEntities := func(c context.Context) error {
		var err error
		entityRows, err = st.EntityTextSearchIn(c, q, opt.scope, limit)
		if err != nil {
			entityRows = nil
			return fmt.Errorf("search: entity text leg: %w", err)
		}
		return nil
	}
	var err error
	switch kind {
	case "entity":
		err = readEntities(ctx)
	case "chunk":
		err = readChunks(ctx)
	default:
		reads, readCtx := errgroup.WithContext(ctx)
		reads.Go(func() error { return readChunks(readCtx) })
		reads.Go(func() error { return readEntities(readCtx) })
		err = reads.Wait()
	}
	// Observation callbacks need not be concurrency-safe.
	if kind != "entity" {
		opt.recordLeg("chunk_bm25", len(chunkRows))
	}
	if kind != "chunk" {
		opt.recordLeg("entity_text", len(entityRows))
	}
	if err != nil {
		return nil, err
	}
	// Keep a small margin to fuse completed lexical rows if the
	// optional embedding or vector read uses the rest of the budget.
	optional := ctx
	if deadline, ok := ctx.Deadline(); ok && opt.contextual && emb != nil {
		var cancel context.CancelFunc
		optional, cancel = context.WithDeadline(ctx, deadline.Add(-12*time.Millisecond))
		defer cancel()
	}
	var vectors queryVectorLegs
	if emb != nil && ctx.Err() == nil {
		vectorCtx, cancel := context.WithCancel(optional)
		defer cancel()
		vectors = prepareQueryVectors(vectorCtx, st, emb, q, kind, opt)
	}

	var entities []Hit
	if kind != "chunk" {
		var entityFuture *QueryEmbedding
		if vectors.entity {
			entityFuture = vectors.future
		}
		entities = entityCandidates(optional, st, entityRows, entityFuture, limit, opt)
	}

	if kind == "entity" {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return topHits(entities, limit), nil
	}
	chunks, denseUsed := chunkHits(optional, chunkRows, vectors.chunk, vectors.future, q, limit, opt)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if kind == "chunk" {
		return chunks, nil
	}
	chunks, expanded := graphPassages(ctx, st, entities, chunks, q, limit, opt)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return mixedHits(entities, chunks, q, limit, denseUsed || expanded, opt), nil
}

type queryVectorLegs struct {
	chunk  chunkDenseStore
	entity bool
	future *QueryEmbedding
}

func prepareQueryVectors(ctx context.Context, st Store, emb QueryEmbedder, q, kind string, opt options) queryVectorLegs {
	space := embeddingSpace(emb)
	dense := eligibleChunkDense(ctx, st, space, kind, opt)
	entity := kind != "chunk" && eligibleEntityVector(ctx, st, space)
	if !entity && dense == nil {
		return queryVectorLegs{}
	}
	future, shared := emb.(*QueryEmbedding)
	if !shared {
		var maximum time.Duration
		if dense != nil {
			maximum = 500 * time.Millisecond
		}
		future = newQueryEmbedding(ctx, emb, q, vectorTimeout(ctx, maximum))
	}
	future.start()
	return queryVectorLegs{chunk: dense, entity: entity, future: future}
}

// Mixed search keeps the lexical ordering when dense contributes no hits.
// With dense evidence, exact entity names lead and the remaining kinds
// alternate by within-kind rank. One-slot evidence requests prefer a passage
// when there is no exact entity.
func mixedHits(entities, chunks []Hit, q string, limit int, denseUsed bool, opt options) []Hit {
	if len(chunks) != 0 && opt.observePassage != nil {
		opt.observePassage(chunks[0])
	}
	if !denseUsed {
		return topHits(append(entities, chunks...), limit)
	}
	entities = topHits(entities, len(entities))
	hits := make([]Hit, 0, min(limit, len(entities)+len(chunks)))
	for i, hit := range entities {
		if strings.EqualFold(strings.TrimSpace(q), hit.Title) {
			hits = append(hits, hit)
			entities = append(entities[:i], entities[i+1:]...)
			break
		}
	}
	first, second := chunks, entities
	if len(hits) == 0 && !opt.reservePassage {
		first, second = entities, chunks
	}
	for i := 0; len(hits) < limit && i < max(len(first), len(second)); i++ {
		if i < len(first) {
			hits = append(hits, first[i])
		}
		if i < len(second) && len(hits) < limit {
			hits = append(hits, second[i])
		}
	}
	return hits
}

type entityVectorReadiness interface {
	EntityVectorEligible(context.Context, string) (bool, error)
}

func eligibleEntityVector(ctx context.Context, st Store, space string) bool {
	probe, ok := st.(entityVectorReadiness)
	if !ok {
		return true
	}
	readCtx, cancel := vectorReadContext(ctx)
	defer cancel()
	eligible, err := probe.EntityVectorEligible(readCtx, space)
	if err != nil {
		slog.WarnContext(ctx, "search: entity vector readiness check failed", "err", err)
	}
	return err == nil && eligible
}

// entityCandidates keeps both legs' hits until the final ranking, which can
// also include chunks in auto mode.
func entityCandidates(ctx context.Context, st Store, recs []graph.EntitySearchRow, future *QueryEmbedding, limit int, opt options) []Hit {
	rows := make(map[string]graph.EntitySearchRow, len(recs))
	textLeg := make([]string, 0, len(recs))
	for _, r := range recs {
		rows[r.ID] = r
		textLeg = append(textLeg, r.ID)
	}

	legs := [][]string{textLeg}
	if future != nil {
		embedCtx, cancel := vectorBudget(ctx, 0)
		vec, err := future.Wait(embedCtx)
		cancel()
		if err == nil && len(vec) != 0 {
			readCtx, cancel := vectorReadContext(ctx)
			kept := entityVectorRanks(readCtx, st, vec, limit, opt.scope, rows)
			cancel()
			opt.recordLeg("entity_vector", len(kept))
			legs = append(legs, kept)
		}
	}

	fused := FuseRanks(legs)
	hits := make([]Hit, 0, len(fused))
	for id, score := range fused {
		row := rows[id]
		hits = append(hits, Hit{
			Domain: row.Domain, Kind: "entity", ID: id, Title: row.Name, Score: score, Snippet: row.Type, mentions: row.MentionCount, verifiedName: row.VerifiedName,
		})
	}
	return hits
}

type entityVectorStore interface {
	EntityVectorRound(context.Context, []float64, int, graph.Scope, int) ([]graph.EntitySearchRow, error)
}

func entityVectorRanks(ctx context.Context, st Store, vec []float64, limit int, scope graph.Scope, rows map[string]graph.EntitySearchRow) []string {
	if rounds, ok := st.(entityVectorStore); ok {
		depth := limit
		if !scope.All() {
			depth = 5 * min(limit, maxChunkANNDepth/5)
		}
		var best []graph.EntitySearchRow
		for {
			batch, err := rounds.EntityVectorRound(ctx, vec, depth, scope, limit)
			if err != nil {
				slog.DebugContext(ctx, "search: entity ANN round failed", "depth", depth, "err", err)
				break
			}
			if ctx.Err() != nil {
				break
			}
			if len(batch) > len(best) {
				best = batch
			}
			if scope.All() || len(best) >= limit || depth >= maxChunkANNDepth {
				break
			}
			depth = min(depth*2, maxChunkANNDepth)
		}
		kept := make([]string, 0, len(best))
		for _, r := range best {
			if scope.Contains(r.Domain) {
				rows[r.ID] = r
				kept = append(kept, r.ID)
			}
		}
		return kept
	}
	vectorLimit := limit
	if !scope.All() {
		vectorLimit *= 5
	}
	ranked, err := st.EntityVectorSearch(ctx, vec, vectorLimit)
	if err != nil || ctx.Err() != nil {
		if err != nil {
			slog.WarnContext(ctx, "search: entity vector leg unavailable", "err", err)
		}
		return nil
	}
	var unknown []string
	for _, id := range ranked {
		if _, known := rows[id]; !known {
			unknown = append(unknown, id)
		}
	}
	if len(unknown) > 0 {
		resolved, err := st.EntitySearchRowsByID(ctx, unknown)
		if err != nil {
			slog.WarnContext(ctx, "search: vector entity lookup failed", "err", err)
		}
		if ctx.Err() != nil {
			return nil
		}
		if err == nil {
			for _, r := range resolved {
				if _, known := rows[r.ID]; !known {
					rows[r.ID] = r
				}
			}
		}
	}
	kept := make([]string, 0, min(len(ranked), limit))
	for _, id := range ranked {
		if row, known := rows[id]; known && scope.Contains(row.Domain) {
			kept = append(kept, id)
			if len(kept) == limit {
				break
			}
		}
	}
	return kept
}

func chunkHits(ctx context.Context, recs []graph.ChunkSearchRow, dense chunkDenseStore, future *QueryEmbedding, q string, limit int, opt options) ([]Hit, bool) {
	byID := make(map[string]graph.ChunkSearchRow, len(recs))
	lexical := make([]string, 0, len(recs))
	for _, row := range recs {
		byID[row.ID] = row
		lexical = append(lexical, row.ID)
	}
	var semantic []string
	if dense != nil {
		semantic = chunkDenseRanks(ctx, dense, future, limit, opt, byID)
	}
	fused := FuseRanks([][]string{lexical, semantic})
	hits := make([]Hit, 0, len(fused))
	for id, score := range fused {
		r := byID[id]
		hits = append(hits, Hit{
			Domain: r.Domain, Kind: "chunk", ID: id, DocID: r.DocID, Title: r.Title, Score: score,
			DocumentDate: r.DocumentDate, DocumentDateSource: r.DocumentDateSource,
		})
	}
	if opt.contextual {
		return contextualHits(topHits(hits, len(hits)), byID, q, limit), len(semantic) > 0
	}
	hits = topHits(hits, limit)
	words := snippetQuery(q)
	for i, h := range hits {
		hits[i].Snippet = Snippet(byID[h.ID].Text, words)
	}
	return hits, len(semantic) > 0
}

// snippetQuery returns the query's search words, longest first, so the
// snippet centres on the most specific word the index matched (a raw query
// such as "l'Acme-Max" never occurs verbatim in the text).
func snippetQuery(q string) string {
	words := graph.TextQueryWords(q)
	sort.SliceStable(words, func(i, j int) bool {
		return utf8.RuneCountInString(words[i]) > utf8.RuneCountInString(words[j])
	})
	return strings.Join(words, " ")
}

// topHits sorts by descending score and ascending id. Within each tied run
// of entities, it ranks by descending mentions without crossing chunk hits.
func topHits(hits []Hit, limit int) []Hit {
	sort.SliceStable(hits, func(i, j int) bool {
		if hits[i].Score != hits[j].Score {
			return hits[i].Score > hits[j].Score
		}
		return hits[i].ID < hits[j].ID
	})
	for start := 0; start < len(hits); {
		end := start + 1
		if hits[start].Kind == "entity" {
			for end < len(hits) && hits[end].Kind == "entity" && hits[end].Score == hits[start].Score {
				end++
			}
			if end-start > 1 {
				tied := hits[start:end]
				sort.SliceStable(tied, func(i, j int) bool {
					return tied[i].mentions > tied[j].mentions
				})
			}
		}
		start = end
	}
	if len(hits) > limit {
		hits = hits[:limit]
	}
	return hits
}

// Snippet returns a 120-byte window of text around the first occurrence of
// a query token, falling back to the text start.
func Snippet(text, q string) string {
	center := 0
	for _, tok := range strings.Fields(strings.ToLower(q)) {
		if idx, ok := caseInsensitiveIndex(text, tok); ok {
			center = idx + len(tok)/2
			break
		}
	}
	return graph.ExcerptWindow(text, center, 120)
}

// caseInsensitiveIndex finds the byte offset of tok inside text with a
// rune-wise EqualFold comparison. A lowercased copy is not usable for this:
// Unicode case mappings (U+212A KELVIN SIGN, U+1E9E, U+0130, ...) change
// UTF-8 lengths, so offsets into the copy drift from the original.
func caseInsensitiveIndex(text, tok string) (int, bool) {
	toks := []rune(tok)
	if len(toks) == 0 {
		return 0, false
	}
	for i := 0; i < len(text); {
		j := i
		matched := 0
		for _, tr := range toks {
			if j >= len(text) {
				break
			}
			r, size := utf8.DecodeRuneInString(text[j:])
			if !strings.EqualFold(string(r), string(tr)) && strings.ToLower(string(r)) != strings.ToLower(string(tr)) {
				break
			}
			j += size
			matched++
		}
		if matched == len(toks) {
			return i, true
		}
		_, size := utf8.DecodeRuneInString(text[i:])
		i += size
	}
	return 0, false
}

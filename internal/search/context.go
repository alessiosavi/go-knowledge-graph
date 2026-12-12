package search

import (
	"cmp"
	"context"
	"log/slog"
	"maps"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/alessiosavi/go-knowledge-graph/internal/graph"
)

// Coordinator lives for one authorized request. Scope, providers, embedding
// space and search configuration are immutable across its reads.
type Coordinator struct {
	ctx                      context.Context
	store                    Store
	embed                    QueryEmbedder
	scope                    graph.Scope
	futures, reads, channels sync.Map
}
type readKey struct {
	query, entity, settings string
	entityLimit             int
	window                  graph.DateWindow
}

type Evidence struct {
	Passages, Entities []Hit
	Incomplete         bool
}

func NewCoordinator(ctx context.Context, store Store, emb QueryEmbedder, scope graph.Scope) *Coordinator {
	scope.Domains = slices.Clone(scope.Domains)
	return &Coordinator{ctx: ctx, store: store, embed: emb, scope: scope}
}

func (c *Coordinator) Embedding(q string) *QueryEmbedding {
	if c.embed == nil {
		return nil
	}
	f, _ := c.futures.LoadOrStore(q, NewQueryEmbedding(c.ctx, c.embed, q))
	return f.(*QueryEmbedding)
}

// EntityLimit lets explicit entity and mixed searches request a larger
// result set. Product and passage searches use ten independent candidates.
func EntityLimit(limit int) Option {
	return func(o *options) { o.entityLimit = min(100, max(10, limit)) }
}

// Start looks up both channels independently of the catalogue and of one
// another. Waiting twice, even in concurrent tool calls, does not reread.
func (c *Coordinator) Start(q, entity string, window graph.DateWindow, opts ...Option) func() Evidence {
	opt := options{entityLimit: 10}
	for _, apply := range opts {
		apply(&opt)
	}
	opt.scope, opt.window, opt.contextual = c.scope, window, true
	var settings strings.Builder
	for _, key := range slices.Sorted(maps.Keys(opt.legOverrides)) {
		if opt.legOverrides[key] {
			settings.WriteByte('+')
		} else {
			settings.WriteByte('-')
		}
		settings.WriteString(key)
		settings.WriteByte(0)
	}
	key := readKey{q, entity, settings.String(), opt.entityLimit, window}
	type flight struct {
		done     chan struct{}
		evidence Evidence
	}
	work := &flight{done: make(chan struct{})}
	current, reused := c.reads.LoadOrStore(key, work)
	if !reused {
		go func() {
			defer close(work.done)
			work.evidence = c.collect(key, opt)
		}()
	} else {
		slog.DebugContext(c.ctx, "retrieval reused", "channel", "context")
	}
	f := current.(*flight)
	return func() Evidence { <-f.done; return f.evidence }
}

func (c *Coordinator) collect(k readKey, opt options) Evidence {
	start := time.Now()
	ctx, cancel := context.WithTimeout(c.ctx, 350*time.Millisecond)
	defer cancel()
	type result struct {
		hits []Hit
		err  error
		legs map[string]int
	}
	read := func(kind string, limit int) <-chan result {
		ch := make(chan result, 1)
		q := k.query
		if kind == "entity" {
			q = k.entity
		}
		type channelKey struct {
			kind, query, settings string
			limit                 int
			window                graph.DateWindow
		}
		key := channelKey{kind, q, k.settings, limit, k.window}
		lookup := sync.OnceValue(func() result {
			legs := map[string]int{}
			var emb QueryEmbedder
			if future := c.Embedding(q); future != nil {
				emb = future
			}
			hits, err := Query(ctx, c.store, emb, q, kind, limit, func(o *options) { *o = opt; o.observeLeg = func(key string, n int) { legs[key] = n } })
			return result{hits, err, legs}
		})
		current, reused := c.channels.LoadOrStore(key, lookup)
		if reused {
			slog.DebugContext(ctx, "retrieval reused", "channel", kind)
		}
		go func() { ch <- current.(func() result)() }()
		return ch
	}
	passages, entities := read("chunk", 20), read("entity", k.entityLimit)
	var out Evidence
	for _, leg := range []struct {
		name string
		ch   <-chan result
		dst  *[]Hit
	}{{"chunk", passages, &out.Passages}, {"entity", entities, &out.Entities}} {
		var r result
		select {
		case r = <-leg.ch:
		case <-ctx.Done():
			select {
			case r = <-leg.ch:
			default:
				r.err = ctx.Err()
			}
		}
		for name, n := range r.legs {
			opt.recordLeg(name, n)
		}
		if r.err != nil {
			out.Incomplete = true
		}
		for _, h := range r.hits {
			if c.scope.Contains(h.Domain) && (h.Kind != "chunk" || h.DocID != "") {
				*leg.dst = append(*leg.dst, h)
			}
		}
		slog.DebugContext(ctx, "retrieval channel", "channel", leg.name, "candidates", len(*leg.dst), "failed", r.err != nil, "timeout", ctx.Err() != nil, "elapsed", time.Since(start))
	}
	if ctx.Err() == nil {
		out.Passages, _ = graphPassages(ctx, c.store, out.Entities, out.Passages, k.query, 20, opt)
	}
	return out
}

type Relation struct {
	From      string `json:"from"`
	To        string `json:"to"`
	Type      string `json:"type"`
	Confirmed bool   `json:"confirmed"`
}

// Continues reports whether two confirmed edges support an ordered traversal.
// Reversing the second traversal preserves its original source direction.
func (a Relation) Continues(b Relation, reverseSecond bool) bool {
	if reverseSecond {
		b.From, b.To = b.To, b.From
	}
	return a.Confirmed && b.Confirmed && a.Type != "" && b.Type != "" &&
		a.From != "" && a.To != "" && b.To != "" && a.To == b.From && a.From != b.To
}

type Provenance struct {
	Relations []Relation `json:"relations,omitempty"`
	Origins   []Origin   `json:"origins,omitempty"`
}
type Origin struct {
	ID       string `json:"id"`
	Document string `json:"document_id"`
	Domain   string `json:"domain"`
}

var imageMarkup = regexp.MustCompile("(?is)!\\[[^]]*\\]\\([^)]*\\)|<img\\b[^>]*>|<!--\\s*image\\s*-->")

func normalized(text string) []string {
	return graph.ProductSearchTokens(graph.FoldProductSearchText(text))
}

// Compare folded words while retaining offsets into the original UTF-8 text.
func matchExpression(text string, q []string) (tier, coverage, center int) {
	if len(q) == 0 {
		return
	}
	words := graph.TextQueryWords(text)
	positions := make([]int, len(words))
	offset := 0
	wanted := map[string]bool{}
	for _, w := range q {
		wanted[w] = true
	}
	for i, w := range words {
		offset += strings.Index(text[offset:], w)
		positions[i] = offset
		offset += len(w)
		words[i] = graph.FoldProductSearchText(w)
		if wanted[words[i]] {
			if coverage == 0 {
				center = positions[i]
			}
			coverage++
			delete(wanted, words[i])
		}
	}
	if coverage*2 >= len(q) {
		tier = 2
	} else {
		tier = 1
	}
	// A natural question can contain the expression inside a longer
	// sentence. A shared pair is useful for quoting, never for inferring
	// a product or a relationship. Keep exact whole expressions first.
	if len(q) >= 4 && len(q) <= 64 {
		for i := 1; i < len(words); i++ {
			// Do not infer a definition from a partial match on a
			// model number or another identifier. Whole queries still match.
			if len(words[i-1]) < 3 || len(words[i]) < 3 || strings.ContainsFunc(words[i-1], unicode.IsNumber) || strings.ContainsFunc(words[i], unicode.IsNumber) {
				continue
			}
			for j := 1; j < len(q); j++ {
				if words[i-1] == q[j-1] && words[i] == q[j] {
					tier = 4
					center = (positions[i-1] + positions[i]) / 2
					break
				}
			}
			if tier == 4 {
				break
			}
		}
	}
	for i, w := range words {
		if w != q[0] {
			continue
		}
		next := 1
		j := i + 1
		for ; next < len(q) && j < min(i+len(q)+5, len(words)); j++ {
			if words[j] == q[next] {
				next++
			}
		}
		if next == len(q) {
			center = (positions[i] + positions[j-1]) / 2
			if j-i == len(q) {
				tier = 5
				return
			}
			tier = max(tier, 3)
		}
	}
	return
}

// DirectContext rechecks the visible excerpt after fitting. A bare
// repetition of the question adds no explanatory context.
func DirectContext(text string, query []string) bool {
	tier, _, _ := matchExpression(text, query)
	return tier == 5 && len(normalized(text)) > len(query) || tier == 4 && len(normalized(text)) > 2
}

// Phrase rank precedes fused rank. Prefer a new document within the same
// quality tier. Keep duplicate source IDs without repeating the excerpt.
func contextualHits(hits []Hit, rows map[string]graph.ChunkSearchRow, q string, limit int) []Hit {
	query := normalized(q)
	var ranked []Hit
	for _, h := range hits {
		text := strings.TrimSpace(imageMarkup.ReplaceAllString(rows[h.ID].Text, ""))
		if len(graph.TextQueryWords(text)) == 0 {
			continue
		}
		tier, coverage, center := matchExpression(text, query)
		h.tier, h.coverage = tier, coverage
		h.Direct = tier == 5
		h.Snippet = graph.ExcerptWindow(text, center, 512)
		ranked = append(ranked, h)
	}
	slices.SortStableFunc(ranked, func(a, b Hit) int { return cmp.Or(cmp.Compare(b.tier, a.tier), cmp.Compare(b.coverage, a.coverage)) })
	seen, docs := map[string]int{}, map[string]bool{}
	var distinct []Hit
	for _, h := range ranked {
		key := strings.Join(normalized(h.Snippet), " ")
		if i, ok := seen[key]; ok {
			if distinct[i].Provenance == nil {
				distinct[i].Provenance = &Provenance{}
			}
			distinct[i].Provenance.Origins = append(distinct[i].Provenance.Origins, Origin{h.ID, h.DocID, h.Domain})
			continue
		}
		seen[key] = len(distinct)
		h.repeated = docs[h.DocID]
		docs[h.DocID] = true
		distinct = append(distinct, h)
	}
	slices.SortStableFunc(distinct, func(a, b Hit) int {
		if a.tier != b.tier || a.repeated == b.repeated {
			return cmp.Compare(b.tier, a.tier)
		}
		if a.repeated {
			return 1
		}
		return -1
	})
	return distinct[:min(limit, len(distinct))]
}

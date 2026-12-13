package agent

import (
	"context"
	"encoding/json"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/alessiosavi/go-knowledge-graph/internal/argerr"
	"github.com/alessiosavi/go-knowledge-graph/internal/graph"
	"github.com/alessiosavi/go-knowledge-graph/internal/search"
)

type evidenceKey struct{}
type requestEvidence struct {
	visible            []visibleTool
	clipped            bool
	searchPlanned      bool // Set before launching any workers in the batch.
	findPlanned        bool
	jsonOutput         bool
	customInstructions bool
	seen               *seenIndex
	coordinator        *search.Coordinator
	products           sync.Map
	resolved           func() string
}

func evidenceFor(ctx context.Context) *requestEvidence {
	e, _ := ctx.Value(evidenceKey{}).(*requestEvidence)
	return e
}

func (s *Server) evidenceContext(ctx context.Context, question string, answer *answerLoopState) context.Context {
	scope := requestScope(ctx)
	e := &requestEvidence{seen: newSeenIndex(), coordinator: search.NewCoordinator(ctx, s.store, s.emb, scope)}
	if answer != nil {
		e.seen = answer.Seen
	}
	e.seen.question = terms(question)
	e.seen.rawQuestion = question
	e.seen.constraint = resolveConstraint(question, e.seen.question, answer)
	e.resolved = sync.OnceValue(func() string {
		if c := e.seen.constraint; len(c.qualifier) > 0 {
			return strings.Join(c.expression, " ") + " " + question
		}
		if answer == nil {
			return question
		}
		var titles []string
		if a := answer.conversation; a != nil && len(a.ProductIDs) > 0 {
			cards, err := s.store.ProductCards(ctx, scope.Root, a.ProductIDs, 0)
			if err == nil {
				for _, id := range a.ProductIDs {
					if owner := cards.Resolved[id]; owner != "" {
						id = owner
					}
					card, ok := cards.Cards[id]
					if ok && card.Domain == scope.Root && slices.Contains(answer.stores, card.Store) && card.Title != "" {
						if len(a.ProductIDs) == 1 && id == card.ProductID {
							e.seen.reference = id
							e.seen.referenceTitle = terms(card.Title)
						}
						titles = append(titles, truncateSearchRunes(card.Title, 120))
					}
				}
			}
		} else {
			for _, ref := range answer.references {
				if id, ok := e.seen.Product(ref.productID); ok && id == ref.productID {
					titles = append(titles, truncateSearchRunes(ref.title, 120))
					if len(answer.references) == 1 {
						e.seen.reference = id
						e.seen.referenceTitle = terms(ref.title)
					}
				}
			}
		}
		if len(titles) == 0 {
			return question
		}
		return strings.Join(titles[:min(len(titles), 3)], " ") + " " + question
	})
	return context.WithValue(ctx, evidenceKey{}, e)
}

func contextHit(h search.Hit) searchHitOut {
	return searchHitOut{Kind: h.Kind, ID: h.ID, Title: truncateSearchRunes(h.Title, 120), Score: &h.Score, Snippet: &h.Snippet,
		DocumentID: h.DocID, Domain: &h.Domain, DocumentDate: h.DocumentDate, DocumentDateSource: h.DocumentDateSource, Direct: h.Direct, Provenance: h.Provenance}
}

// Context is accounted for in the serialized frame before fitting any
// products. Do not truncate a JSON string or expose an omitted source.
func (out *searchOut) addContext(hits []search.Hit) {
	remaining := passageBytes - 2
	for _, h := range hits {
		if len(out.Context) == 3 {
			break
		}
		hit := contextHit(h)
		size, _ := searchHitSize(hit)
		if size > remaining || size > 1364 {
			hit.Title = ""
			hit.Provenance = nil
			snippet := truncateSearchRunes(h.Snippet, 144)
			hit.Snippet = &snippet
			size, _ = searchHitSize(hit)
		}
		if size > remaining {
			continue
		}
		out.Context = append(out.Context, hit)
		remaining -= size
	}
}

const passageBytes = 4096

// Product tools share the same independent read. A scheduled search owns
// its date window, so never supplement that search with unfiltered data.
type productContext struct {
	Context     []searchHitOut `json:"context,omitempty"`
	Incomplete  bool           `json:"incomplete,omitempty"`
	independent bool
}

func (e *requestEvidence) startProductContext(ctx context.Context) func() productContext {
	q := e.resolved()
	// A rejected catalogue call must return immediately. Keep any
	// concurrent observations private until the result is actually joined.
	observer := evalObservation(ctx)
	var local EvalObservation
	if observer != nil {
		ctx = WithEvalObservation(ctx, &local)
	}
	wait := e.coordinator.Start(q, q, graph.DateWindow{}, evalSearchOptions(ctx, nil)...)
	return func() productContext {
		main := wait()
		if observer != nil {
			observer.SearchLegs = append(observer.SearchLegs, local.SearchLegs...)
		}
		var out searchOut
		out.addContext(main.Passages)
		return productContext{Context: out.Context, independent: true, Incomplete: main.Incomplete}
	}
}

// A known card can also be opened without a search.
func directProductEvidence(ctx context.Context, product graph.Product) productContext {
	e := evidenceFor(ctx)
	if e == nil || e.searchPlanned || e.findPlanned || product.ProductID == "" {
		return productContext{}
	}
	e.resolved()
	if e.seen.reference != product.ProductID && !containsWords(e.seen.question, terms(product.Title)) {
		return productContext{}
	}
	return e.startProductContext(ctx)()
}

func (s *Server) coordinatedSearch(ctx context.Context, e *requestEvidence, q, kind string, limit, slots int, w graph.DateWindow) (any, error) {
	if strings.TrimSpace(q) == "" {
		return nil, argerr.New("search: empty query")
	}
	original := e.resolved()
	if len(e.seen.constraint.qualifier) > 0 && slices.Equal(terms(q), e.seen.question) {
		q = original
	}
	start := time.Now()
	entityQ := original
	if kind == "entity" {
		entityQ = q
	}
	opts := evalSearchOptions(ctx, nil)
	if kind == "entity" || kind == "auto" && q == original && limit <= 20 {
		opts = append(opts, search.EntityLimit(limit))
	}
	independent := e.coordinator.Start(original, entityQ, w, opts...)
	if slots == 0 && kind != "auto" {
		slots = s.cfg.Agent.SearchProductSlots()
	}
	type productKey struct {
		Query, Kind string
		Limit       int
	}
	key := productKey{q, kind, slots}
	lookup := sync.OnceValues(func() (searchOut, error) {
		var future *search.QueryEmbedding
		enabled := s.cfg.ProductText.Search && slots > 0 && len(graph.TextQueryWords(q)) > 0
		availability := search.ProductMeaningAvailability(enabled, s.emb)
		if enabled && availability == "" {
			future = e.coordinator.Embedding(q)
		}
		return s.productResults(ctx, q, requestScope(ctx).Root, kind, slots, enabled, availability, future, searchOut{Hits: []searchHitOut{}})
	})
	shared, reused := e.products.LoadOrStore(key, lookup)
	out, err := shared.(func() (searchOut, error))()
	main := independent()
	if err != nil {
		return nil, err
	}
	out.Hits = slices.Clone(out.Hits)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	out.Incomplete = main.Incomplete || out.ProductsError != ""
	out.independent = true
	if kind == "chunk" || kind == "entity" {
		out.Catalogue = out.Hits
		out.Hits = []searchHitOut{}
	}
	var regular []search.Hit
	switch {
	case kind == "product":
	case kind != "entity" && (limit > 20 || q != original):
		var emb search.QueryEmbedder
		if f := e.coordinator.Embedding(q); f != nil {
			emb = f
		}
		opts := []search.Option{search.InScope(requestScope(ctx)), search.InDateWindow(w), search.ReservePassage(nil)}
		regular, err = search.Query(ctx, s.store, emb, q, kind, limit, evalSearchOptions(ctx, opts)...)
		if err != nil && ctx.Err() != nil {
			return nil, ctx.Err()
		}
		out.Incomplete = out.Incomplete || err != nil
	case kind == "chunk":
		regular = main.Passages
	case kind == "entity":
		regular = main.Entities
	default:
		for i := range max(len(main.Entities), len(main.Passages)) {
			if i < len(main.Passages) {
				regular = append(regular, main.Passages[i])
			}
			if i < len(main.Entities) {
				regular = append(regular, main.Entities[i])
			}
		}
	}
	for _, h := range regular {
		if len(out.Hits) >= limit {
			break
		}
		hit := contextHit(h)
		hit.Title = h.Title
		out.Hits = append(out.Hits, hit)
	}
	if kind == "product" || kind == "chunk" {
		for _, h := range main.Entities[:min(10, len(main.Entities))] {
			if len(h.Snippet) > 256 {
				h.Snippet = truncateSearchRunes(h.Snippet, 60)
			}
			out.Entities = append(out.Entities, contextHit(h))
		}
	}
	var reserve []search.Hit
	for _, h := range main.Passages {
		i := slices.IndexFunc(out.Hits, func(v searchHitOut) bool { return v.Kind == "chunk" && v.ID == h.ID })
		if i < 0 {
			reserve = append(reserve, h)
			continue
		}
		if h.Direct {
			out.Hits[i] = contextHit(h)
		}
	}
	out.addContext(reserve)
	slog.DebugContext(ctx, "retrieval catalogue", "reused", reused, "hits", len(out.Hits), "contexts", len(out.Context), "incomplete", out.Incomplete, "duration", time.Since(start), "suggestions", len(out.Suggestions), "timeout", out.ProductsError == "timeout", "skipped", slots == 0)
	// Bound optional metadata, including unusually long source identifiers.
	for {
		frame := out
		frame.Hits = nil
		raw, _ := json.Marshal(frame)
		if len(raw) < toolResultCap/2 {
			break
		}
		if n := len(out.Entities); n > 0 {
			out.Entities = out.Entities[:n-1]
			continue
		}
		if n := len(out.Catalogue); n > 0 {
			out.Catalogue = out.Catalogue[:n-1]
			continue
		}
		break
	}
	return fitSearchHits(out)
}

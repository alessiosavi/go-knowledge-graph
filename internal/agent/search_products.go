package agent

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"slices"
	"time"

	"github.com/alessiosavi/go-knowledge-graph/internal/graph"
	"github.com/alessiosavi/go-knowledge-graph/internal/search"
)

const productSearchTimeout = 200 * time.Millisecond

func (s *Server) searchProductHits(ctx context.Context, query, domain string, limit int) (graph.ProductDiscovery, string) {
	ctx, cancel := context.WithTimeout(ctx, productSearchTimeout)
	defer cancel()
	type result struct {
		discovery graph.ProductDiscovery
		err       error
	}
	results := make(chan result, 1)
	go func() {
		var r result
		if st, ok := s.store.(search.ProductNames); ok {
			r.discovery, r.err = st.DiscoverProducts(ctx, query, domain, limit)
		} else {
			var products []graph.Product
			products, r.err = s.store.SearchProductLinks(ctx, query, domain, limit)
			for _, p := range products[:min(limit, len(products))] {
				r.discovery.Base = append(r.discovery.Base, graph.ProductSuggestion{Product: p, Match: "title"})
			}
		}
		results <- r
	}()
	var found result
	select {
	case found = <-results:
	case <-ctx.Done():
		found.err = ctx.Err()
	}
	switch {
	case ctx.Err() != nil || graph.IsQueryTimeout(ctx, found.err):
		return graph.ProductDiscovery{}, "timeout"
	case errors.Is(found.err, graph.ErrProductLinkSearchTooLarge):
		return graph.ProductDiscovery{}, "index_too_large"
	case found.err != nil:
		slog.WarnContext(ctx, "agent: product search unavailable", "err", found.err)
		return graph.ProductDiscovery{}, "index_unavailable"
	}
	return found.discovery, ""
}

func productSuggestionHit(h graph.ProductSuggestion) searchHitOut {
	p := h.Product
	hit := searchHitOut{Kind: "product", ID: p.ID, Domain: &p.Domain, Store: p.Store, ProductID: p.ProductID,
		Title: truncateSearchRunes(p.Title, 200), Brand: truncateSearchRunes(p.Brand, 80), Match: h.Match}
	switch h.Match {
	case "code":
		hit.NameSpan = h.Span
	case "separator", "edit", "phonetic":
		hit.Match = "name"
		hit.NameReason = h.Match
		hit.NameSpan = h.Span
		hit.Ambiguous = h.Ambiguous
	}
	return hit
}

const nameGuidance = "Name suggestions are unverified. Open get_product before citing. For ambiguous terms keep the ordinary interpretation and require independent context or a matching code from get_chunks. Ask for clarification if unsure."

func (out *searchOut) suggest(query string, candidates []graph.ProductSuggestion) {
	ids := make([]string, len(out.Hits))
	for i, h := range out.Hits {
		ids[i] = h.ID
		if h.Match == "code" {
			continue
		}
		for _, candidate := range candidates {
			if candidate.Product.ID == h.ID && (h.Match == "meaning" || !containsWords(terms(query), terms(candidate.Product.Title))) {
				out.Hits[i].NameSpan = candidate.Span
				out.Hits[i].NameReason = candidate.Match
				out.Hits[i].Ambiguous = true
				out.NameGuidance = nameGuidance
			}
		}
	}
	if extra, ok := graph.AdditionalName(query, candidates, ids); ok {
		hit := productSuggestionHit(extra)
		if size, err := searchHitSize(hit); err == nil && size <= 4096 {
			out.Suggestions = []searchHitOut{hit}
			out.NameGuidance = nameGuidance
		}
	}
}

func (s *Server) searchMeaningHits(ctx context.Context, future *search.QueryEmbedding, out *searchOut, domain string, limit int) {
	remaining := limit - len(out.Hits)
	excluded := make([]string, 0, len(out.Hits))
	for _, hit := range out.Hits {
		excluded = append(excluded, hit.ID)
	}
	err := s.store.CheckProductTextIndex(ctx)
	var result graph.ProductTextSearchResult
	if err == nil {
		var vec []float64
		vec, err = future.Wait(ctx)
		if err == nil {
			result, err = search.ReadProductMeaning(ctx, s.store, vec, domain, remaining, excluded)
		}
	}
	switch {
	case graph.IsQueryTimeout(ctx, err):
		out.MeaningError = "timeout"
		return
	case err != nil:
		slog.WarnContext(ctx, "agent: product meaning search unavailable", "err", err)
		out.MeaningError = "unavailable"
		return
	}
	out.MeaningPartial = result.Partial
	out.MeaningTruncated = result.CandidatesTruncated
	for _, p := range result.Hits[:min(remaining, len(result.Hits))] {
		if len(p.Matched) == 0 {
			continue
		}
		matched := p.Matched[0] // the graph ranks products by their best matched text
		excerpt := truncateSearchRunes(matched.Text, 160)
		excerptCut := matched.ExcerptCut || len(excerpt) < len(matched.Text)
		out.Hits = append(out.Hits, searchHitOut{
			Kind: "product", ID: p.ID, Domain: &p.Domain, Store: p.Store, ProductID: p.ProductID,
			Title: truncateSearchRunes(p.Title, 200), Brand: truncateSearchRunes(p.Brand, 80), Score: &p.Score,
			Match: "meaning", Key: &matched.Key, Checked: &matched.Checked, Excerpt: &excerpt,
			ExcerptCut: &excerptCut, TextTruncated: &matched.TextTruncated,
		})
	}
}

func truncateSearchRunes(text string, limit int) string {
	for offset := range text {
		if limit == 0 {
			return text[:offset]
		}
		limit--
	}
	return text
}

// Fit complete JSON before transcriptResult runs. Reserve space for the
// leading hit and, in a mixed result, the best passage before filling in
// other hits. Emit the selected hits in their original order.
func fitSearchHits(out searchOut) (searchOut, error) {
	if len(out.Hits) == 0 {
		return out, nil
	}
	frame := out
	frame.Hits = []searchHitOut{}
	raw, err := json.Marshal(frame)
	if err != nil {
		return searchOut{}, err
	}
	budget := toolResultCap - len(raw) + 1 // the first hit needs no comma
	sizes := make([]int, len(out.Hits))
	total := 0
	for i, hit := range out.Hits {
		sizes[i], err = searchHitSize(hit)
		if err != nil {
			return searchOut{}, err
		}
		total += sizes[i]
	}
	if total <= budget {
		return out, nil
	}
	matchedProducts := out.Hits[0].Match != ""
	if matchedProducts {
		// Keep identifying and matched evidence on every product before
		// considering dropping any products.
		for i, hit := range out.Hits {
			if hit.Kind != "product" {
				break
			}
			hit.Domain, hit.Score = nil, nil
			hit.Title, hit.Brand, hit.Store = "", "", ""
			out.Hits[i] = hit
			total -= sizes[i]
			sizes[i], err = searchHitSize(hit)
			if err != nil {
				return searchOut{}, err
			}
			total += sizes[i]
		}
		if total <= budget {
			return out, nil
		}
	}

	// Reserve enough room for the largest possible omission count before
	// choosing hits. The field's actual count is set after selection.
	frame.HitsOmitted = len(out.Hits)
	raw, err = json.Marshal(frame)
	if err != nil {
		return searchOut{}, err
	}
	budget = toolResultCap - len(raw) + 1

	passage := slices.IndexFunc(out.Hits, func(hit searchHitOut) bool { return hit.Kind == "chunk" })
	if passage > 0 {
		if sizes[0]+sizes[passage] > budget {
			hit := &out.Hits[passage]
			hit.Title = truncateSearchRunes(hit.Title, 200)
			sizes[passage], err = searchHitSize(*hit)
			if err != nil {
				return searchOut{}, err
			}
		}
		budget -= sizes[passage]
		if budget < 0 {
			return searchOut{}, errors.New("required search hit exceeds the agent result budget")
		}
	}
	if !matchedProducts && sizes[0] > budget {
		hit := &out.Hits[0]
		if hit.Kind == "product" {
			*hit, sizes[0], err = compactSearchProduct(*hit, budget)
		} else {
			hit.Title = truncateSearchRunes(hit.Title, 200)
			sizes[0], err = searchHitSize(*hit)
		}
		if err != nil {
			return searchOut{}, err
		}
		if hit.Kind != "product" && sizes[0] > budget {
			return searchOut{}, errors.New("required search hit exceeds the agent result budget")
		}
	}

	hits := out.Hits[:0]
	omitProducts := false
	for i, hit := range out.Hits {
		if i == passage && passage > 0 {
			hits = append(hits, hit) // already paid for
			continue
		}
		if hit.Match != "" && (omitProducts || sizes[i] > budget) {
			// Keep a prefix of the ranked products even when a later
			// product would fit in the space left by an omitted one.
			omitProducts = true
			continue
		}
		if sizes[i] <= budget {
			hits = append(hits, hit)
			budget -= sizes[i]
		}
	}
	out.HitsOmitted = len(out.Hits) - len(hits)
	out.Hits = hits
	return out, nil
}

func searchHitSize(hit searchHitOut) (int, error) {
	raw, err := json.Marshal(hit)
	return len(raw) + 1, err // include a separator between hits
}

func compactSearchProduct(hit searchHitOut, budget int) (searchHitOut, int, error) {
	compact := searchHitOut{Kind: hit.Kind, ID: hit.ID, Title: hit.Title}
	size, err := searchHitSize(compact)
	if err != nil || size <= budget {
		return compact, size, err
	}
	compact.Title = ""
	emptySize, err := searchHitSize(compact)
	if err != nil || emptySize >= budget {
		return compact, emptySize, err
	}
	// JSON can use up to six bytes per title rune, including HTML escapes.
	compact.Title = truncateSearchRunes(hit.Title, (budget-emptySize)/6)
	size, err = searchHitSize(compact)
	return compact, size, err
}

func (s *Server) productResults(ctx context.Context, query, domain, kind string, productLimit int, searchMeaning bool, availability string, future *search.QueryEmbedding, out searchOut) (searchOut, error) {
	if productLimit > 0 {
		meaningCtx := ctx
		if future != nil && kind == "product" {
			var cancel context.CancelFunc
			meaningCtx, cancel = context.WithTimeout(ctx, s.cfg.ProductText.SearchBudget())
			defer cancel()
		}
		discovery, issue := s.searchProductHits(ctx, query, domain, productLimit)
		out.ProductsError = issue
		out.NamesPartial = discovery.Partial
		for _, h := range discovery.Base {
			hit := productSuggestionHit(h)
			if hit.Match != "code" {
				hit.Match = ""
			}
			out.Hits = append(out.Hits, hit)
		}
		if s.cfg.ProductText.Search {
			for i := range out.Hits {
				if out.Hits[i].Match == "" {
					out.Hits[i].Match = "title"
				}
			}
			if searchMeaning && len(out.Hits) < productLimit {
				out.MeaningError = availability
				if future != nil {
					if kind == "auto" {
						var cancel context.CancelFunc
						meaningCtx, cancel = context.WithTimeout(ctx, s.cfg.ProductText.AutoBudget())
						defer cancel()
					}
					s.searchMeaningHits(meaningCtx, future, &out, domain, productLimit)
				}
			}
		}
		if len(discovery.Names) > 0 {
			out.suggest(query, discovery.Names)
		}
		if err := ctx.Err(); err != nil {
			return out, err
		}
	}
	return out, nil
}

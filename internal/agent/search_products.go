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

func (s *Server) searchProductHits(ctx context.Context, hits []searchHitOut, query, domain string, limit int) ([]searchHitOut, string) {
	ctx, cancel := context.WithTimeout(ctx, productSearchTimeout)
	defer cancel()
	type result struct {
		products []graph.Product
		err      error
	}
	results := make(chan result, 1)
	go func() {
		products, err := s.store.SearchProductLinks(ctx, query, domain, limit)
		if ctx.Err() != nil {
			err = ctx.Err()
		}
		results <- result{products, err}
	}()

	var found result
	select {
	case found = <-results:
	case <-ctx.Done():
		found.err = ctx.Err()
	}
	switch {
	case graph.IsQueryTimeout(ctx, found.err):
		return hits, "timeout"
	case errors.Is(found.err, graph.ErrProductLinkSearchTooLarge):
		return hits, "index_too_large"
	case found.err != nil:
		slog.WarnContext(ctx, "agent: product search unavailable", "err", found.err)
		return hits, "index_unavailable"
	}
	for _, p := range found.products[:min(limit, len(found.products))] {
		hits = append(hits, searchHitOut{
			Kind: "product", ID: p.ID, Domain: &p.Domain, Store: p.Store, ProductID: p.ProductID,
			Title: truncateSearchRunes(p.Title, 200), Brand: truncateSearchRunes(p.Brand, 80),
		})
	}
	return hits, ""
}

func (s *Server) searchMeaningHits(ctx context.Context, future *search.QueryEmbedding, out *searchOut, domain string, limit int, kind string) {
	tool := ctx
	if kind == "auto" {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(tool, s.cfg.ProductText.AutoBudget())
		defer cancel()
	}
	remaining := limit - len(out.Hits)
	excluded := make([]string, 0, len(out.Hits))
	for _, hit := range out.Hits {
		excluded = append(excluded, hit.ID)
	}
	err := s.store.CheckProductTextIndex(ctx)
	if err == nil && kind == "auto" && answerMode(ctx) != nil && !future.Started() {
		// Answer mode has no entity leg that waits for the question embedding.
		// Allow the same wait here, then start the budget for the read.
		if _, err = future.WaitWithinVectorBudget(tool); err == nil {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(tool, s.cfg.ProductText.AutoBudget())
			defer cancel()
		}
	}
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

// Fit complete JSON before transcriptResult runs. Omit extra products first.
// Reserve space for the leading hit and, in a mixed result, the best passage
// before filling in other hits. Emit the selected hits in their original order.
func fitSearchHits(out searchOut) (searchOut, error) {
	if len(out.Hits) == 0 {
		return out, nil
	}
	frame := out
	frame.Hits = []searchHitOut{}
	room := func(omitted int) (int, error) {
		frame.HitsOmitted = omitted
		raw, err := json.Marshal(frame)
		return toolResultCap - len(raw) + 1, err // the first hit needs no comma
	}
	budget, err := room(0)
	if err != nil {
		return searchOut{}, err
	}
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
	if out.extraProducts > 0 {
		budget, err = room(out.extraProducts)
		if err != nil {
			return searchOut{}, err
		}
		end := slices.IndexFunc(out.Hits, func(hit searchHitOut) bool { return hit.Kind != "product" })
		if end < 0 {
			end = len(out.Hits)
		}
		for total > budget && out.HitsOmitted < out.extraProducts {
			out.HitsOmitted++
			total -= sizes[end-out.HitsOmitted]
		}
		out.Hits = slices.Delete(out.Hits, end-out.HitsOmitted, end)
		sizes = slices.Delete(sizes, end-out.HitsOmitted, end)
		if total <= budget {
			return out, nil
		}
	}
	if dropped := dropSearchReferences(out.Hits, total-budget); dropped > 0 {
		total -= dropped
		if total <= budget {
			return out, nil
		}
		for i, hit := range out.Hits {
			sizes[i], err = searchHitSize(hit)
			if err != nil {
				return searchOut{}, err
			}
		}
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
	budget, err = room(out.HitsOmitted + len(out.Hits))
	if err != nil {
		return searchOut{}, err
	}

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
	out.HitsOmitted += len(out.Hits) - len(hits)
	out.Hits = hits
	return out, nil
}

// dropSearchReferences cuts the lowest-ranked references first, preserving
// each group's total. It returns the number of encoded bytes saved.
func dropSearchReferences(hits []searchHitOut, excess int) int {
	saved := 0
	for i := len(hits) - 1; i >= 0 && saved < excess; i-- {
		hit := &hits[i]
		for len(hit.SameText) > 0 && saved < excess {
			last := len(hit.SameText) - 1
			raw, _ := json.Marshal(hit.SameText[last]) // The reference contains only strings.
			hit.SameText = hit.SameText[:last]
			saved += len(raw)
			if last == 0 {
				saved += len(`,"same_text":[]`) // omitempty drops the entire field.
			} else {
				saved++ // separator
			}
		}
	}
	return saved
}

func searchHitSize(hit searchHitOut) (int, error) {
	raw, err := json.Marshal(hit)
	return len(raw) + 1, err // include a separator between hits
}

func compactSearchProduct(hit searchHitOut, budget int) (searchHitOut, int, error) {
	compact := searchHitOut{Kind: hit.Kind, ID: hit.ID, Title: hit.Title, Event: hit.Event}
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

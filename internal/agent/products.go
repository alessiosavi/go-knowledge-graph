package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/alessiosavi/go-knowledge-graph/internal/argerr"
	"github.com/alessiosavi/go-knowledge-graph/internal/graph"
	"github.com/alessiosavi/go-knowledge-graph/internal/search"
)

const (
	productSearchDefaultLimit = 10
	productSearchMaxLimit     = 20
	// transcriptResult adds no bytes to a complete result. Reserve 256 bytes
	// for fixed chat/plan framing plus a 512-byte margin. The cap is on
	// decoded result text; call IDs, arguments, and HTTP JSON escaping are
	// outside that text.
	productResultFrameReserve = 256
	productResultMargin       = 512
	agentResultBudget         = toolResultCap - productResultFrameReserve - productResultMargin
)

var errProductToolBudget = errors.New("product tool metadata exceeds the agent result budget")

type productDetailOut struct {
	graph.ProductDetailWithMentions
	productContext
	FeaturesOmitted   int `json:"features_omitted,omitempty"`
	MentionsOmitted   int `json:"mentions_omitted_for_budget,omitempty"`
	PagesOmitted      int `json:"pages_omitted_for_budget,omitempty"`
	VariantsTruncated int `json:"variants_truncated,omitempty"`

	selectedVariant string
}

type productFeatureOut struct {
	graph.ProductFeature
	Released      bool     `json:"released"`
	NumericSearch bool     `json:"numeric_search"`
	Stores        []string `json:"stores"`
}

type productFeaturesOut struct {
	ActiveReleaseID *string             `json:"active_release_id"`
	Features        []productFeatureOut `json:"features"`
	Truncated       bool                `json:"truncated,omitempty"`
	Omitted         int                 `json:"omitted,omitempty"`
}

func (s *Server) toolGetProduct(ctx context.Context, raw json.RawMessage) (any, error) {
	var args struct {
		graph.ProductLookup
		WithMentions  json.RawMessage `json:"with_mentions"`
		MentionsLimit json.RawMessage `json:"mentions_limit"`
	}
	if err := decodeArgs(raw, &args); err != nil {
		return nil, err
	}
	var withMentions *bool
	if args.WithMentions != nil {
		if err := json.Unmarshal(args.WithMentions, &withMentions); err != nil || withMentions == nil {
			return nil, argerr.New("with_mentions must be a boolean")
		}
	}
	var limit *int
	if args.MentionsLimit != nil {
		if err := json.Unmarshal(args.MentionsLimit, &limit); err != nil || limit == nil || !graph.ValidMentionsLimit(*limit) {
			return nil, argerr.New(fmt.Sprintf("mentions_limit must be an integer between 1 and %d", graph.MaxMentionsLimit))
		}
	}
	scope := requestScope(ctx)
	domain, err := productToolDomain(scope, args.Domain)
	if err != nil {
		return nil, err
	}
	args.Domain = domain
	if !scope.All() {
		args.SeedDomain = domain
	}
	var detail graph.ProductDetailWithMentions
	if withMentions == nil || *withMentions {
		detail, _, err = s.store.GetProductWithMentions(ctx, args.ProductLookup)
	} else {
		detail.ProductDetail, err = s.store.GetProduct(ctx, args.ProductLookup)
	}
	if errors.Is(err, graph.ErrProductReadInput) {
		return nil, argerr.Wrap(err)
	}
	if err != nil {
		return nil, err
	}
	displayLimit := 0 // The shared read uses zero for its default display limit.
	if limit != nil {
		displayLimit = *limit
	}
	detail.LimitMentions(displayLimit)
	featureCount, pageCount, mentionCount := len(detail.Features), len(detail.Pages), 0
	if detail.ProductMentionFields != nil {
		mentionCount = len(detail.Mentions)
	}
	// Reserve the first page and mention when present. Fit features before
	// additional pages and mentions, preserving the order within each list.
	firstPage, firstMention := min(1, pageCount), min(1, mentionCount)
	extraPages, extraMentions := pageCount-firstPage, mentionCount-firstMention
	textCount := 0
	if detail.ProductTextFields != nil {
		textCount = min(8, len(detail.Texts))
	}
	evidenceCount := textCount + featureCount + extraPages + extraMentions
	selectedCount := 0
	if detail.SelectedVariant != "" {
		selectedCount = 1
	}
	variantCount := len(detail.Variants)
	evidence := directProductEvidence(ctx, detail.Product)
	prefix := func(n int) productDetailOut {
		variants := max(0, n-evidenceCount-selectedCount)
		selected := n > evidenceCount
		n = min(n, evidenceCount)
		texts := min(n, textCount)
		features := min(n-texts, featureCount)
		remaining := n - texts - features
		pages := firstPage + min(remaining, extraPages)
		mentions := firstMention + max(0, remaining-extraPages)
		out := productDetailOut{
			ProductDetailWithMentions: detail,
			productContext:            evidence,
			FeaturesOmitted:           featureCount - features,
			MentionsOmitted:           mentionCount - mentions,
			PagesOmitted:              pageCount - pages,
			selectedVariant:           detail.SelectedVariant,
		}
		out.Variants = detail.Variants[:variants]
		if !selected {
			out.SelectedVariant = ""
		}
		out.Features = detail.Features[:features]
		out.Pages = detail.Pages[:pages]
		if detail.ProductTextFields != nil {
			out.ProductTextFields = &graph.ProductTextFields{
				Texts: detail.Texts[:texts], TextsOmitted: detail.TextsOmitted + len(detail.Texts) - texts,
			}
		}
		if detail.ProductMentionFields != nil {
			fields := *detail.ProductMentionFields
			fields.Mentions = fields.Mentions[:mentions]
			out.ProductMentionFields = &fields
		}
		return out
	}
	count := evidenceCount + selectedCount + variantCount
	out, err := fitProductResult(count, prefix)
	if errors.Is(err, errProductToolBudget) && len(evidence.Context) > 0 {
		// A large mandatory card frame can crowd out the entire supplement.
		// Preserve the card, but do not grant coverage from hidden passages.
		evidence = productContext{Incomplete: true}
		out, err = fitProductResult(count, prefix)
	}
	if err != nil || len(out.Variants) == variantCount {
		return out, err
	}
	out.VariantsTruncated = variantCount - len(out.Variants)
	wire, err := json.Marshal(out)
	if len(wire) > agentResultBudget {
		out.VariantsTruncated = 0
	}
	return out, err
}

type featureProductsOut struct {
	graph.ProductSearchResult
	productContext
	continuation bool
}

type meaningProductsOut struct {
	search.ProductQueryResult
	productContext
}

func (s *Server) toolFindProducts(ctx context.Context, raw json.RawMessage) (any, error) {
	var args graph.ProductSearchRequest
	if err := decodeArgs(raw, &args); err != nil {
		return nil, err
	}
	domain, err := productToolDomain(requestScope(ctx), args.Domain)
	if err != nil {
		return nil, err
	}
	args.Domain = domain
	if args.Name != nil {
		return nil, argerr.New("use search with kind product for catalogue names")
	}
	finish := func() productContext { return productContext{} }
	if e := evidenceFor(ctx); e != nil && !e.searchPlanned {
		finish = e.startProductContext(ctx)
	}
	if query := args.MeaningQuery(); query != "" {
		embedder := s.emb
		if e := evidenceFor(ctx); e != nil && embedder != nil {
			embedder = e.coordinator.Embedding(query)
		}
		out, err := search.FindProductsQuery(ctx, s.store, embedder, s.cfg.ProductText, args)
		if errors.Is(err, graph.ErrProductReadInput) {
			err = argerr.Wrap(err)
		}
		if err != nil {
			return nil, err
		}
		return fitProductQueryResult(meaningProductsOut{out, finish()})
	}
	limit := productSearchDefaultLimit
	if args.Limit != nil && *args.Limit > 0 {
		limit = min(*args.Limit, productSearchMaxLimit)
	}
	args.Limit = &limit
	page, err := s.store.FindProductPage(ctx, args)
	if errors.Is(err, graph.ErrProductReadInput) {
		return nil, argerr.Wrap(err)
	}
	if err != nil {
		return nil, err
	}
	evidence := finish()
	// Charge only fields actually added to the result. The enclosing
	// braces are shared, and a non-empty supplement adds one comma.
	budget := agentResultBudget
	if len(evidence.Context) != 0 || evidence.Incomplete {
		frame, err := json.Marshal(evidence)
		if err != nil {
			return nil, err
		}
		budget -= len(frame) - 1
	}
	out, err := page(budget)
	return featureProductsOut{out, evidence, args.Cursor != ""}, err
}

func productToolDomain(scope graph.Scope, domain string) (string, error) {
	if domain == "" {
		return scope.Root, nil
	}
	if !scope.Contains(domain) {
		return "", argerr.New("domain outside the request scope")
	}
	return domain, nil
}

func fitProductQueryResult(out meaningProductsOut) (meaningProductsOut, error) {
	out.Hits = slices.Clone(out.Hits)
	for i := range out.Hits {
		hit := &out.Hits[i]
		hit.Matched = slices.Clone(hit.Matched[:min(1, len(hit.Matched))])
		if len(hit.Matched) == 0 {
			continue
		}
		match := &hit.Matched[0]
		runes := []rune(match.Text)
		if len(runes) > 160 {
			match.Text = string(runes[:160])
			match.ExcerptCut = true
		}
	}
	wire, err := json.Marshal(out)
	if err != nil || len(wire) <= agentResultBudget {
		return out, err
	}
	for i := range out.Hits {
		out.Hits[i].Title = ""
		out.Hits[i].Brand = ""
	}
	return fitProductResult(len(out.Hits), func(n int) meaningProductsOut {
		page := out
		page.Hits = out.Hits[:n]
		return page
	})
}

func (s *Server) toolListFeatures(ctx context.Context, raw json.RawMessage) (any, error) {
	var args struct {
		Query string `json:"query"`
	}
	if err := decodeArgs(raw, &args); err != nil {
		return nil, err
	}
	listed, err := s.store.ListProductFeatures(ctx)
	if err != nil {
		return nil, err
	}
	var scopeStores map[string]bool
	if root := requestScope(ctx).Root; root != "" {
		// Store bindings and the registry come from separate read snapshots.
		stores, err := s.store.ListProductStores(ctx)
		if err != nil {
			return nil, err
		}
		scopeStores = make(map[string]bool)
		for _, store := range stores.Stores {
			if store.Domain == root {
				scopeStores[store.Store] = true
			}
		}
	}
	query := strings.ToLower(args.Query)
	out := productFeaturesOut{ActiveReleaseID: listed.ActiveReleaseID, Features: []productFeatureOut{}}
	// The graph listing orders definitions by ID.
	for _, feature := range listed.Features {
		if query != "" && !strings.Contains(strings.ToLower(feature.ID), query) && !strings.Contains(strings.ToLower(feature.Name), query) {
			continue
		}
		item := productFeatureOut{ProductFeature: feature.ProductFeature, Stores: []string{}}
		inScope := scopeStores == nil
		for _, key := range feature.Keys {
			if scopeStores != nil && !scopeStores[key.Store] {
				continue
			}
			inScope = true
			if key.Released {
				item.Released = true
				item.NumericSearch = item.NumericSearch || key.NumericSearch
				item.Stores = append(item.Stores, key.Store)
			}
		}
		if inScope {
			slices.Sort(item.Stores)
			item.Stores = slices.Compact(item.Stores)
			out.Features = append(out.Features, item)
		}
	}
	return fitProductResult(len(out.Features), func(n int) productFeaturesOut {
		page := out
		page.Features = out.Features[:n]
		page.Omitted = len(out.Features) - n
		page.Truncated = page.Omitted > 0
		return page
	})
}

// fitProductResult checks the complete encoding before looking for the largest
// prefix that fits with omission fields present. Each additional entry costs
// more than the omission count can shrink.
func fitProductResult[T any](count int, prefix func(int) T) (T, error) {
	full := prefix(count)
	wire, err := json.Marshal(full)
	if err != nil || len(wire) <= agentResultBudget {
		return full, err
	}
	base := prefix(0)
	wire, err = json.Marshal(base)
	if err != nil {
		return base, err
	}
	if len(wire) > agentResultBudget {
		return base, errProductToolBudget
	}
	low, high := 0, count
	for high-low > 1 {
		middle := low + (high-low)/2
		candidate := prefix(middle)
		wire, err := json.Marshal(candidate)
		if err != nil {
			return candidate, err
		}
		if len(wire) <= agentResultBudget {
			low = middle
		} else {
			high = middle
		}
	}
	return prefix(low), nil
}

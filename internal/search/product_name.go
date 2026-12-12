package search

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/alessiosavi/go-knowledge-graph/internal/graph"
)

var ErrProductNameUnavailable = errors.New("product name discovery unavailable")

// ProductNames is optional for deployments that serve only feature reads.
type ProductNames interface {
	DiscoverProducts(context.Context, string, string, int) (graph.ProductDiscovery, error)
}

type ProductNameResult struct {
	Mode    string                    `json:"mode"`
	Hits    []graph.ProductSuggestion `json:"hits"`
	Partial bool                      `json:"partial,omitempty"`
}

func FindProductsName(ctx context.Context, store any, req graph.ProductSearchRequest) (ProductNameResult, error) {
	out := ProductNameResult{Mode: "name", Hits: []graph.ProductSuggestion{}}
	if req.Name == nil || strings.TrimSpace(*req.Name) == "" || req.Query != nil || req.Feature != "" || req.Value != nil || req.Min != nil || req.Max != nil || req.Cursor != "" {
		return out, fmt.Errorf("%w: supply a nonempty name with only domain and limit", graph.ErrProductReadInput)
	}
	q := strings.TrimSpace(*req.Name)
	limit, err := req.ValidateProductTextQuery(q)
	if err != nil {
		return out, err
	}
	names, ok := store.(ProductNames)
	if !ok {
		return out, ErrProductNameUnavailable
	}
	candidates, err := names.DiscoverProducts(ctx, q, req.Domain, limit)
	if err != nil {
		return out, err
	}
	out.Hits = graph.MergeProductNames(candidates.Base, candidates.Names, limit)
	out.Partial = candidates.Partial
	return out, nil
}

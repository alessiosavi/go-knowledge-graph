package search

import (
	"context"
	"errors"
	"testing"

	"github.com/alessiosavi/go-knowledge-graph/internal/graph"
)

type simulatedNames struct {
	calls int
	fail  error
}

func (s *simulatedNames) DiscoverProducts(ctx context.Context, q, domain string, limit int) (graph.ProductDiscovery, error) {
	s.calls++
	if s.fail != nil {
		return graph.ProductDiscovery{}, s.fail
	}
	if err := ctx.Err(); err != nil {
		return graph.ProductDiscovery{}, err
	}
	if q != "stone" || domain != "shop" {
		return graph.ProductDiscovery{}, nil
	}
	return graph.ProductDiscovery{Base: []graph.ProductSuggestion{{Product: graph.Product{ID: "a"}, Match: "title"}}, Names: []graph.ProductSuggestion{{Product: graph.Product{ID: "b"}, Match: "separator", Ambiguous: true}}}, nil
}

func TestNameDiscoveryJourney(t *testing.T) {
	s := &simulatedNames{}
	name := " stone "
	r := graph.ProductSearchRequest{Name: &name, Domain: "shop"}
	out, err := FindProductsName(t.Context(), s, r)
	if err != nil || len(out.Hits) != 2 || out.Hits[0].Product.ID != "a" || !out.Hits[1].Ambiguous {
		t.Fatal(out, err)
	}
	r.Query = &name
	if _, err := FindProductsName(t.Context(), s, r); !errors.Is(err, graph.ErrProductReadInput) || s.calls != 1 {
		t.Fatal(err)
	}
	r.Query = nil
	s.fail = context.DeadlineExceeded
	if _, err := FindProductsName(t.Context(), s, r); !errors.Is(err, s.fail) {
		t.Fatal(err)
	}
}

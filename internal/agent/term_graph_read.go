package agent

import (
	"context"
	"encoding/json"
	"errors"
	"slices"

	"github.com/alessiosavi/go-knowledge-graph/internal/graph"
	"github.com/alessiosavi/go-knowledge-graph/internal/vocabulary"
)

type termProductStore interface {
	vocabulary.StoreBinding
	GetVocabularyProduct(context.Context, Scope, string) (graph.ProductDetail, error)
}

type termGraphReader struct {
	vocabulary.EvidenceChecker
	server *Server
	store  termProductStore
}

var _ TermReader = termGraphReader{}

// TermReader exposes the scoped catalogue tool reads for explicit callers.
func (s *Server) TermReader() (TermReader, error) {
	store, ok := s.store.(interface {
		vocabulary.EvidenceChecker
		termProductStore
	})
	if !ok {
		return nil, errors.New("agent store does not support vocabulary reads")
	}
	return termGraphReader{EvidenceChecker: store, server: s, store: store}, nil
}

func (r termGraphReader) checkScope(ctx context.Context, scope Scope) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !graph.ValidDomain(scope.Domain) || scope.Store == "" {
		return vocabulary.ErrScopeUnavailable
	}
	exists, stores, err := r.store.DomainStores(ctx, scope.Domain)
	if err != nil {
		return err
	}
	if !exists || len(stores) != 1 || stores[0] != scope.Store {
		return vocabulary.ErrScopeUnavailable
	}
	return ctx.Err()
}

func (r termGraphReader) SearchProducts(ctx context.Context, scope Scope, query string, limit int) ([]Hit, SearchFlags, error) {
	if err := r.checkScope(ctx, scope); err != nil {
		return nil, SearchFlags{}, err
	}
	ctx = withScope(ctx, graph.Exact(scope.Domain))
	out, err := r.server.searchHits(ctx, searchArgs{Kind: "product", Query: query, Limit: limit})
	if err != nil {
		return nil, SearchFlags{}, err
	}
	// Fitting can remove the fields used to establish a hit's scope.
	out.Hits = slices.DeleteFunc(out.Hits, func(hit searchHitOut) bool {
		return hit.Kind != "product" || hit.Domain == nil || *hit.Domain != scope.Domain || hit.Store != scope.Store
	})
	out, err = fitSearchHits(out)
	if err != nil {
		return nil, SearchFlags{}, err
	}
	flags := SearchFlags{
		ProductsError: out.ProductsError, MeaningError: out.MeaningError, HitsOmitted: out.HitsOmitted,
		MeaningPartial: out.MeaningPartial, MeaningTruncated: out.MeaningTruncated,
	}
	if out.ProductsError != "" || out.MeaningError != "" {
		return nil, flags, nil
	}
	if err := r.checkScope(ctx, scope); err != nil {
		return nil, flags, err
	}
	hits := make([]Hit, 0, len(out.Hits))
	for _, hit := range out.Hits {
		hits = append(hits, Hit{ID: hit.ID})
	}
	return hits, flags, nil
}

func (r termGraphReader) ReadProduct(ctx context.Context, scope Scope, productID string) (TermProduct, error) {
	detail, err := r.store.GetVocabularyProduct(ctx, scope, productID)
	if err != nil {
		return TermProduct{}, err
	}
	values := make([]string, 0, len(detail.Features))
	for _, feature := range detail.Features {
		values = append(values, feature.Raw)
	}
	return TermProduct{
		CanonicalID: detail.ID,
		Record:      termProductRecord(detail.Product, values),
		fitPayload: func() (json.RawMessage, error) {
			// Use with_mentions:false. Mentions require a separate read across snapshots.
			fitted, err := fitProductDetail(graph.ProductDetailWithMentions{ProductDetail: detail})
			if err != nil {
				return nil, err
			}
			return json.Marshal(fitted)
		},
	}, nil
}

func termProductRecord(product graph.Product, values []string) vocabulary.ProductRecord {
	record := vocabulary.ProductRecord{Title: product.Title, Category: product.Category, Subcategory: product.Subcategory, FeatureValues: values}
	if product.ProductType != nil {
		record.ProductType = *product.ProductType
	}
	return record
}

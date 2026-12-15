package agent

import (
	"context"
	"encoding/json"
	"errors"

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
	args, err := json.Marshal(struct {
		Kind  string `json:"kind"`
		Query string `json:"query"`
		Limit int    `json:"limit"`
	}{Kind: "product", Query: query, Limit: limit})
	if err != nil {
		return nil, SearchFlags{}, err
	}
	result, err := r.server.toolSearch(withScope(ctx, graph.Exact(scope.Domain)), args)
	if err != nil {
		return nil, SearchFlags{}, err
	}
	out := result.(searchOut)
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
		if hit.Kind == "product" && hit.Domain != nil && *hit.Domain == scope.Domain && hit.Store == scope.Store {
			hits = append(hits, Hit{ID: hit.ID})
		}
	}
	return hits, flags, nil
}

func (r termGraphReader) ReadProduct(ctx context.Context, scope Scope, productID string) (TermProduct, error) {
	detail, err := r.store.GetVocabularyProduct(ctx, scope, productID)
	if err != nil {
		return TermProduct{}, err
	}
	record := vocabulary.ProductRecord{
		Title: detail.Title, Category: detail.Category, Subcategory: detail.Subcategory,
		FeatureValues: make([]string, 0, len(detail.Features)),
	}
	if detail.ProductType != nil {
		record.ProductType = *detail.ProductType
	}
	for _, feature := range detail.Features {
		record.FeatureValues = append(record.FeatureValues, feature.Raw)
	}
	// The term open uses with_mentions:false. Identifier mentions are a
	// separate tool read across snapshots and are not term evidence.
	fitted, err := fitProductDetail(graph.ProductDetailWithMentions{ProductDetail: detail})
	if err != nil {
		return TermProduct{}, err
	}
	payload, err := json.Marshal(fitted)
	if err != nil {
		return TermProduct{}, err
	}
	return TermProduct{CanonicalID: detail.ID, Record: record, Payload: payload}, nil
}

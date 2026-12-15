package graph

import (
	"context"
	"fmt"
)

type ProductCards struct {
	Cards    map[string]ProductCard
	AsOf     CardsAsOf
	Resolved map[string]string // Requested ID to canonical owner ID.
}

type ProductCard struct {
	Product
	Features        []ProductEvidence
	FeaturesOmitted int
}

type CardsAsOf struct {
	ReleaseID     *string
	ActivationSeq *int64
	Stores        []StoreWatermark
}

type StoreWatermark struct {
	Store                     string
	MaterializedActivationSeq *int64
}

const maxCardFeatures = 40

// Both subqueries aggregate without grouping at their boundaries. The release
// row survives even if there are no bound stores or requested products.
// Check the seed domain and source identity after matching the indexed graph ID.
const productCardsQuery = `
OPTIONAL MATCH (m:GkgMeta {id:'product_release'})
WITH m.value AS release_id, m.activation_seq AS activation_seq
CALL {
    MATCH (s:ProductStore {domain:$domain})
    WITH s ORDER BY s.store
    RETURN collect({store:s.store, materialized_activation_seq:s.materialized_activation_seq}) AS stores
}
CALL {
    WITH release_id
    UNWIND $products AS wanted
    WITH release_id, wanted.id AS lookup_id, wanted.store AS lookup_store, wanted.product_id AS lookup_product_id, wanted.requested AS requested` + resolveProductID + `
    WHERE ` + productLookupSourceMatches + ` AND p.domain = $domain
    WITH p, release_id, collect(DISTINCT requested) AS requested_ids
    OPTIONAL MATCH (p)-[e:HAS_FEATURE]->(f:FeatureRev)
    WHERE e.release_id = release_id
    WITH p, requested_ids, f, e ORDER BY f.id, e.source_key
    WITH p, requested_ids, collect(CASE WHEN e IS NOT NULL THEN {feature:f, edge:e} END) AS evidence
    WITH p, requested_ids, size(evidence) AS total, evidence[..$max_features] AS selected,
        CASE WHEN $include_feature_values THEN [row IN evidence | row.edge.raw] ELSE [] END AS feature_values
    RETURN collect({product:properties(p), requested_ids:requested_ids, features_omitted:total-size(selected),
        features:[row IN selected | {feature:properties(row.feature), edge:properties(row.edge)}],
        feature_values:feature_values}) AS cards
}
RETURN release_id, activation_seq, stores, cards`

// ProductCards reads active evidence and domain store watermarks in one snapshot.
// Cards are keyed by the owner's source product ID, including for variant lookups.
// Missing and out-of-domain IDs are omitted.
func (s *Store) ProductCards(ctx context.Context, domain string, productIDs []string, maxFeatures int) (ProductCards, error) {
	return s.productCards(ctx, domain, productIDs, maxFeatures, nil)
}

// ProductCardsWithFeatureValues includes uncapped raw feature values keyed by
// canonical product ID from the same snapshot as the display cards.
func (s *Store) ProductCardsWithFeatureValues(ctx context.Context, domain string, productIDs []string, maxFeatures int) (ProductCards, map[string][]string, error) {
	values := make(map[string][]string)
	cards, err := s.productCards(ctx, domain, productIDs, maxFeatures, values)
	return cards, values, err
}

func (s *Store) productCards(ctx context.Context, domain string, productIDs []string, maxFeatures int, featureValues map[string][]string) (ProductCards, error) {
	products := make([]map[string]any, 0, len(productIDs))
	seen := make(map[string]bool, len(productIDs))
	for _, productID := range productIDs {
		if seen[productID] {
			continue
		}
		seen[productID] = true
		id, store, sourceID, err := resolveProductLookup(ProductLookup{ID: productID})
		if err != nil {
			continue
		}
		products = append(products, map[string]any{
			"id": id, "store": store, "product_id": sourceID, "requested": productID,
		})
	}
	rows, err := s.runRead(ctx, productCardsQuery, map[string]any{
		"domain": domain, "products": products, "max_features": min(maxCardFeatures, max(0, maxFeatures)),
		"include_feature_values": featureValues != nil,
	})
	if err != nil {
		return ProductCards{}, fmt.Errorf("graph: product cards: %w", err)
	}
	return readProductCards(rows[0].AsMap(), featureValues)
}

func readProductCards(row map[string]any, featureValues map[string][]string) (ProductCards, error) {
	stores := productProp[[]any](row, "stores")
	cards := productProp[[]any](row, "cards")
	out := ProductCards{
		Cards:    make(map[string]ProductCard, len(cards)),
		Resolved: make(map[string]string, len(cards)),
		AsOf: CardsAsOf{
			ReleaseID: productOptional[string](row, "release_id"), ActivationSeq: productOptional[int64](row, "activation_seq"),
			Stores: make([]StoreWatermark, 0, len(stores)),
		},
	}
	for _, store := range stores {
		props, ok := store.(map[string]any)
		if !ok {
			return ProductCards{}, fmt.Errorf("unexpected product store properties %T", store)
		}
		out.AsOf.Stores = append(out.AsOf.Stores, StoreWatermark{
			Store: productProp[string](props, "store"), MaterializedActivationSeq: productOptional[int64](props, "materialized_activation_seq"),
		})
	}
	for _, card := range cards {
		props, ok := card.(map[string]any)
		if !ok {
			return ProductCards{}, fmt.Errorf("unexpected product card properties %T", card)
		}
		rows := productProp[[]any](props, "features")
		item := ProductCard{
			Product:         readProduct(productProp[map[string]any](props, "product")),
			Features:        make([]ProductEvidence, 0, len(rows)),
			FeaturesOmitted: int(productProp[int64](props, "features_omitted")),
		}
		for _, row := range rows {
			evidence, ok := row.(map[string]any)
			if !ok {
				return ProductCards{}, fmt.Errorf("unexpected product evidence properties %T", row)
			}
			feature := readProductFeatureRev(productProp[map[string]any](evidence, "feature"))
			value, err := readProductEvidence(feature, productProp[map[string]any](evidence, "edge"))
			if err != nil {
				return ProductCards{}, err
			}
			item.Features = append(item.Features, value)
		}
		out.Cards[item.ProductID] = item
		if featureValues != nil {
			raw := productProp[[]any](props, "feature_values")
			values := make([]string, 0, len(raw))
			for _, value := range raw {
				if text, ok := value.(string); ok {
					values = append(values, text)
				}
			}
			featureValues[item.ProductID] = values
		}
		for _, requested := range productProp[[]any](props, "requested_ids") {
			if id, ok := requested.(string); ok {
				out.Resolved[id] = item.ProductID
			}
		}
	}
	return out, nil
}

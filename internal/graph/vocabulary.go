package graph

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"

	"github.com/alessiosavi/go-knowledge-graph/internal/productobs"
	"github.com/alessiosavi/go-knowledge-graph/internal/vocabulary"
	"github.com/neo4j/neo4j-go-driver/v6/neo4j"
)

var _ vocabulary.EvidenceChecker = (*Store)(nil)

const vocabularySingleStore = `
MATCH (:Domain {id:$domain})
MATCH (binding:ProductStore {domain:$domain})
WITH count(*) AS binding_count, min(binding.store) AS bound_store
WHERE binding_count = 1 AND bound_store = $store
`

// Passage reads the full text of a chunk of a current, ready document in the
// exact domain. The binding is checked in the same read as the chunk.
func (s *Store) Passage(ctx context.Context, scope vocabulary.Scope, id string) (vocabulary.Passage, error) {
	if !ValidDomain(scope.Domain) || scope.Store == "" {
		return vocabulary.Passage{}, vocabulary.ErrPassageNotFound
	}
	rows, err := s.runRead(ctx, vocabularySingleStore+`
MATCH (c:Chunk {id:$id})
MATCH (d:Document {id:c.doc_id})
WHERE c.domain = $domain AND d.domain = $domain AND d.status = $done
RETURN c.id AS id, c.text AS text`, map[string]any{
		"id": id, "domain": scope.Domain, "store": scope.Store, "done": string(StatusDone),
	})
	if err != nil {
		return vocabulary.Passage{}, vocabularyReadError("passage", err)
	}
	if len(rows) == 0 {
		return vocabulary.Passage{}, vocabulary.ErrPassageNotFound
	}
	text, isNull, err := neo4j.GetRecordValue[string](rows[0], "text")
	if err != nil {
		return vocabulary.Passage{}, vocabularyReadError("passage", err)
	}
	if isNull {
		return vocabulary.Passage{}, vocabulary.ErrPassageNotFound
	}
	raw := []byte(text)
	return vocabulary.Passage{ID: getString(rows[0], "id"), Text: raw, SHA256: fmt.Sprintf("%x", sha256.Sum256(raw))}, nil
}

// RecordText reads a canonical Product's own attribute using its graph ID or
// its exact source identity. The binding and owner are checked in the same read.
func (s *Store) RecordText(ctx context.Context, scope vocabulary.Scope, productID, textKey string) (string, bool, error) {
	if !ValidDomain(scope.Domain) || scope.Store == "" {
		return "", false, nil
	}
	id, store, sourceID, err := resolveProductLookup(ProductLookup{ID: productID})
	if err != nil || (store != "" && store != scope.Store) {
		return "", false, nil
	}
	rows, err := s.runRead(ctx, vocabularySingleStore+`
MATCH (p:Product {id:$id})
WHERE p.domain = $domain AND p.store = $store AND ($product = '' OR p.product_id = $product)
MATCH (p)-[e:HAS_TEXT]->(n:ProductText)
WHERE n.store = p.store AND e.variant_position IS NULL AND e.key = $key
RETURN DISTINCT n.text AS text LIMIT 2`, map[string]any{
		"id": id, "product": sourceID,
		"domain": scope.Domain, "store": scope.Store, "key": textKey,
	})
	if err != nil {
		return "", false, vocabularyReadError("record text", err)
	}
	if len(rows) != 1 {
		return "", false, nil
	}
	text, isNull, err := neo4j.GetRecordValue[string](rows[0], "text")
	if err != nil {
		return "", false, vocabularyReadError("record text", err)
	}
	return text, !isNull, nil
}

// GetVocabularyProduct reads the complete scoped product and its evidence in
// one snapshot. The caller can fit the detail after checking all observations.
func (s *Store) GetVocabularyProduct(ctx context.Context, scope vocabulary.Scope, productID string) (ProductDetail, error) {
	if !ValidDomain(scope.Domain) || scope.Store == "" {
		return ProductDetail{}, vocabulary.ErrScopeUnavailable
	}
	lookup := ProductLookup{ID: productID, SeedDomain: scope.Domain, WithTexts: true}
	id, store, sourceID, err := resolveProductLookup(lookup)
	if err != nil {
		return ProductDetail{}, err
	}
	if store != "" && store != scope.Store {
		return ProductDetail{}, ErrNotFound
	}
	var out ProductDetail
	err = s.runReadTx(ctx, func(tx neo4j.ManagedTransaction) error {
		binding, err := txRows(ctx, tx, vocabularySingleStore+`RETURN bound_store`, map[string]any{
			"domain": scope.Domain, "store": scope.Store,
		})
		if err != nil {
			return err
		}
		if len(binding) != 1 {
			return vocabulary.ErrScopeUnavailable
		}
		detail, domain, err := txReadProduct(ctx, tx, id, store, sourceID, lookup, scope.Store)
		if err != nil {
			return err
		}
		pages := newProductPageSelection(productPageLimit)
		if err := txResolveDirectProductPages(ctx, tx, detail.ID, domain, detail.Link, scope.Domain, &pages); err != nil {
			return err
		}
		if !pages.full() && domain == scope.Domain {
			detail.PagesPartial, err = txVocabularyProductPage(ctx, tx, scope, detail, &pages)
			if err != nil {
				return err
			}
		}
		detail.Pages = pages.pages
		if err := txLoadProductPageChunks(ctx, tx, detail.Pages); err != nil {
			return err
		}
		detail.PagesMissing = len(detail.Pages) == 0 && detail.PagesPartial == ""
		out = detail
		return nil
	})
	if err != nil {
		return ProductDetail{}, vocabularyReadError("product", err)
	}
	return out, nil
}

func txVocabularyProductPage(ctx context.Context, tx neo4j.ManagedTransaction, scope vocabulary.Scope, detail ProductDetail, pages *productPageSelection) (string, error) {
	key, ok := productobs.ProductPageKey(detail.Link)
	if !ok {
		return "", nil
	}
	// The shared catalogue index can be from a different snapshot. Check
	// uniqueness for this key in the one bound store in the product transaction.
	rows, err := tx.Run(ctx, `
MATCH (p:Product {store:$store})
WHERE p.product_id IS NOT NULL AND p.id <> $id
RETURN p.link AS link LIMIT $limit`, map[string]any{
		"store": scope.Store, "id": detail.ID, "limit": maxProductLinkRows + 1,
	})
	if err != nil {
		return "", err
	}
	for i := 0; rows.Next(ctx); i++ {
		if i >= maxProductLinkRows {
			_, err := rows.Consume(ctx)
			return productPageIndexTooLarge, err
		}
		if k, ok := productobs.ProductPageKey(getString(rows.Record(), "link")); ok && k == key {
			_, err := rows.Consume(ctx)
			return "", err
		}
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	return "", txAppendProductPageKey(ctx, tx, scope.Domain, key, pages)
}

func vocabularyReadError(operation string, err error) error {
	if errors.Is(err, ErrQueryTimeout) {
		err = errors.Join(context.DeadlineExceeded, err)
	}
	return fmt.Errorf("graph: vocabulary %s: %w", operation, err)
}

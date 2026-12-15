package graph

import (
	"context"
	"crypto/sha256"
	"fmt"

	"github.com/alessiosavi/go-knowledge-graph/internal/vocabulary"
	"github.com/neo4j/neo4j-go-driver/v6/neo4j"
)

var _ vocabulary.EvidenceChecker = (*Store)(nil)

// Passage reads the full text of a chunk of a current, ready document in the
// exact domain. The binding is checked in the same read as the chunk.
func (s *Store) Passage(ctx context.Context, scope vocabulary.Scope, id string) (vocabulary.Passage, error) {
	if !ValidDomain(scope.Domain) || scope.Store == "" {
		return vocabulary.Passage{}, vocabulary.ErrPassageNotFound
	}
	rows, err := s.runRead(ctx, `
MATCH (:ProductStore {store:$store, domain:$domain})
MATCH (c:Chunk {id:$id})
MATCH (d:Document {id:c.doc_id})
WHERE c.domain = $domain AND d.domain = $domain AND d.status = $done
RETURN c.id AS id, c.text AS text`, map[string]any{
		"id": id, "domain": scope.Domain, "store": scope.Store, "done": string(StatusDone),
	})
	if err != nil {
		return vocabulary.Passage{}, fmt.Errorf("graph: vocabulary passage: %w", err)
	}
	if len(rows) == 0 {
		return vocabulary.Passage{}, vocabulary.ErrPassageNotFound
	}
	text, isNull, err := neo4j.GetRecordValue[string](rows[0], "text")
	if err != nil || isNull {
		return vocabulary.Passage{}, vocabulary.ErrPassageNotFound
	}
	raw := []byte(text)
	return vocabulary.Passage{ID: getString(rows[0], "id"), Text: raw, SHA256: fmt.Sprintf("%x", sha256.Sum256(raw))}, nil
}

// RecordText returns the exact stored attribute text for a product in scope,
// with the same product ID resolution as get_product.
func (s *Store) RecordText(ctx context.Context, scope vocabulary.Scope, productID, textKey string) (string, bool, error) {
	if !ValidDomain(scope.Domain) || scope.Store == "" {
		return "", false, nil
	}
	id, store, sourceID, err := resolveProductLookup(ProductLookup{ID: productID})
	if err != nil {
		return "", false, fmt.Errorf("graph: vocabulary record text: %w", err)
	}
	rows, err := s.runRead(ctx, `
MATCH (:ProductStore {store:$store, domain:$domain})
WITH $id AS lookup_id, $lookup_store AS lookup_store, $product AS lookup_product_id`+resolveProductID+`
WHERE p.domain = $domain AND p.store = $store AND `+productLookupSourceMatches+`
MATCH (p)-[e:HAS_TEXT]->(n:ProductText)
WHERE n.store = p.store AND e.variant_position IS NULL AND e.key = $key
RETURN DISTINCT n.text AS text LIMIT 2`, map[string]any{
		"id": id, "lookup_store": store, "product": sourceID,
		"domain": scope.Domain, "store": scope.Store, "key": textKey,
	})
	if err != nil {
		return "", false, fmt.Errorf("graph: vocabulary record text: %w", err)
	}
	if len(rows) != 1 {
		return "", false, nil
	}
	text, isNull, err := neo4j.GetRecordValue[string](rows[0], "text")
	return text, err == nil && !isNull, err
}

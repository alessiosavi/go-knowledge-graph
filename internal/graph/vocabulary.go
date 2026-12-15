package graph

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"strings"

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
RETURN c.id AS id, c.seq AS seq, c.text AS text, d.id AS doc_id, d.title AS title, d.source AS source,
       d.source_kind AS source_kind, d.domain AS domain, `+documentDateColumns("d"), map[string]any{
		"id": id, "domain": scope.Domain, "store": scope.Store, "done": string(StatusDone),
	})
	if err != nil {
		return vocabulary.Passage{}, vocabularyReadError("passage", err)
	}
	if len(rows) == 0 {
		return vocabulary.Passage{}, vocabulary.ErrPassageNotFound
	}
	return vocabularyPassageFromRow(rows[0])
}

func vocabularyPassageFromRow(row *neo4j.Record) (vocabulary.Passage, error) {
	text, isNull, err := neo4j.GetRecordValue[string](row, "text")
	if err != nil {
		return vocabulary.Passage{}, vocabularyReadError("passage", err)
	}
	if isNull {
		return vocabulary.Passage{}, vocabulary.ErrPassageNotFound
	}
	raw := []byte(text)
	doc := recordChunkDocument(row)
	return vocabulary.Passage{
		ID: getString(row, "id"), DocumentID: doc.DocumentID, Seq: getInt(row, "seq"),
		Text: raw, SHA256: fmt.Sprintf("%x", sha256.Sum256(raw)),
		DocumentTitle: doc.Title, Source: doc.Source, SourceKind: doc.SourceKind,
		DocumentDate: doc.DocumentDate, DocumentDateSource: doc.DocumentDateSource,
	}, nil
}

// VocabularyReplacementPassages reads current chunks from explicit documents
// or from the original passage owner's source identity. The owner document ID
// is recoverable from the passage ID even after supersede removed its chunks.
func (s *Store) VocabularyReplacementPassages(ctx context.Context, scope vocabulary.Scope, passageID string, documentIDs []string) ([]vocabulary.Passage, error) {
	if !ValidDomain(scope.Domain) || scope.Store == "" {
		return nil, vocabulary.ErrScopeUnavailable
	}
	params := map[string]any{"domain": scope.Domain, "store": scope.Store, "done": string(StatusDone)}
	var documents string
	if len(documentIDs) != 0 {
		documents = `
UNWIND $ids AS document_id
MATCH (d:Document {id:document_id})`
		params["ids"] = documentIDs
	} else {
		documents = `
MATCH (original:Document {id:$original})
WHERE original.domain = $domain
MATCH (d:Document {source_kind: original.source_kind, source: original.source})`
		params["original"], _, _ = strings.Cut(passageID, "-c")
	}
	rows, err := s.runRead(ctx, vocabularySingleStore+documents+`
WHERE d.domain = $domain AND d.status = $done
OPTIONAL MATCH (d)-[:HAS_CHUNK]->(c:Chunk)
WHERE c.domain = $domain AND c.doc_id = d.id AND c.text IS NOT NULL
RETURN d.id AS document, c.id AS id, c.text AS text
ORDER BY document, c.seq, id`, params)
	if err != nil {
		return nil, vocabularyReadError("replacement passages", err)
	}
	seen := make(map[string]bool, len(documentIDs))
	var passages []vocabulary.Passage
	for _, row := range rows {
		seen[getString(row, "document")] = true
		if getString(row, "id") == "" {
			continue
		}
		passage, err := vocabularyPassageFromRow(row)
		if err != nil {
			return nil, err
		}
		passages = append(passages, passage)
	}
	for _, id := range documentIDs {
		if !seen[id] {
			return nil, fmt.Errorf("replacement document %q is not ready in the requested domain", id)
		}
	}
	return passages, nil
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

// GetVocabularyProduct reads the scoped product, observations and direct page
// evidence in one snapshot, then resolves optional page-key matches.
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
	var domain string
	pages := newProductPageSelection(productPageLimit)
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
		out, domain, err = txReadProduct(ctx, tx, id, store, sourceID, lookup, scope.Store)
		if err != nil {
			return err
		}
		if err := txResolveDirectProductPages(ctx, tx, out.ID, domain, out.Link, scope.Domain, &pages); err != nil {
			return err
		}
		return txLoadProductPageChunks(ctx, tx, pages.pages)
	})
	if err != nil {
		return ProductDetail{}, vocabularyReadError("product", err)
	}
	directCount := len(pages.pages)
	pages, out.PagesPartial = s.resolveProductPageTier(ctx, pages, out.ID, domain, out.Link, scope.Domain)
	out.Pages = pages.pages
	if err := s.loadProductPageChunks(ctx, out.Pages[directCount:]); err != nil {
		return ProductDetail{}, vocabularyReadError("product", err)
	}
	out.PagesMissing = len(out.Pages) == 0 && out.PagesPartial == ""
	return out, nil
}

func vocabularyReadError(operation string, err error) error {
	if errors.Is(err, ErrQueryTimeout) {
		err = errors.Join(context.DeadlineExceeded, err)
	}
	return fmt.Errorf("graph: vocabulary %s: %w", operation, err)
}

package graph

import (
	"context"
	"fmt"
	"time"

	"github.com/neo4j/neo4j-go-driver/v6/neo4j"
)

type ChunkDocument struct {
	DocumentID, Title, Source, SourceKind, Domain string
	DocumentDate                                  *time.Time
	DocumentDateSource                            *string
}

func recordChunkDocument(row *neo4j.Record) ChunkDocument {
	date, source := recordDocumentDate(row)
	return ChunkDocument{
		DocumentID: getString(row, "doc_id"), Title: getString(row, "title"), Source: getString(row, "source"),
		SourceKind: getString(row, "source_kind"), Domain: getString(row, "domain"),
		DocumentDate: date, DocumentDateSource: source,
	}
}

// ChunkDocuments reads the owning document metadata for chunks whose document is in scope.
func (s *Store) ChunkDocuments(ctx context.Context, scope Scope, chunkIDs []string) (map[string]ChunkDocument, error) {
	out := make(map[string]ChunkDocument)
	if len(chunkIDs) == 0 {
		return out, nil
	}
	query := `
UNWIND $ids AS id
MATCH (c:Chunk {id:id})
MATCH (d:Document {id:c.doc_id})`
	params := map[string]any{"ids": chunkIDs}
	// An empty root keeps the legacy predicate: documents without a domain.
	if len(scope.Domains) <= 1 {
		query += "\nWHERE d.domain = $domain"
		params["domain"] = scope.Root
	} else {
		query += "\nWHERE d.domain IN $domains"
		params["domains"] = scope.Domains
	}
	query += `
RETURN c.id AS chunk_id, d.id AS doc_id, d.title AS title, d.source AS source,
       d.source_kind AS source_kind, d.domain AS domain, ` + documentDateColumns("d")
	rows, err := s.runRead(ctx, query, params)
	if err != nil {
		return nil, fmt.Errorf("graph: chunk documents: %w", err)
	}
	for _, row := range rows {
		out[getString(row, "chunk_id")] = recordChunkDocument(row)
	}
	return out, nil
}

// ChunkExcerpts reads scoped chunk text prefixes by ID in a single query.
// It returns one extra character so the caller can detect truncation when
// applying its UTF-8 byte limit. Missing or out-of-scope chunks are omitted.
func (s *Store) ChunkExcerpts(ctx context.Context, scope Scope, chunkIDs []string, textLimit int) (map[string]Chunk, error) {
	out := make(map[string]Chunk)
	if len(chunkIDs) == 0 {
		return out, nil
	}
	query := `
UNWIND $ids AS id
MATCH (c:Chunk {id:id})
MATCH (d:Document {id:c.doc_id})`
	params := map[string]any{"ids": chunkIDs, "textLimit": textLimit + 1}
	if !scope.All() {
		query += "\nWHERE c.domain IN $domains AND d.domain IN $domains"
		params["domains"] = scope.Domains
	}
	query += `
RETURN c.id AS id, c.doc_id AS doc_id, c.domain AS domain,
       substring(coalesce(c.text, ''), 0, $textLimit) AS text`
	rows, err := s.runRead(ctx, query, params)
	if err != nil {
		return nil, fmt.Errorf("graph: chunk excerpts: %w", err)
	}
	for _, row := range rows {
		id := getString(row, "id")
		out[id] = Chunk{ID: id, DocID: getString(row, "doc_id"), Domain: getString(row, "domain"), Text: getString(row, "text")}
	}
	return out, nil
}

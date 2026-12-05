package graph

import (
	"context"
	"fmt"

	"github.com/neo4j/neo4j-go-driver/v6/neo4j"
)

type documentContentRead func(string, map[string]any) ([]*neo4j.Record, error)

const documentContentFields = `d.id AS id, d.source_kind AS source_kind, d.source AS source,
       d.domain AS domain, d.status AS status, d.decoder_input_sha256 AS decoder_input_sha256,
       d.document_date AS raw_document_date, d.product_refs_raw AS product_refs_raw`

const documentContentIdentity = `
MATCH (d:Document {source_kind:$kind, source:$source})`

const documentContentVersions = documentContentIdentity + `
RETURN ` + documentContentFields + `
ORDER BY coalesce(d.version_at, d.created_at) DESC, d.id DESC`

const documentContentCandidates = `
MATCH (d:Document {decoder_input_sha256:$digest})
WHERE d.domain = $domain AND NOT d.status IN ['failed', 'superseded']
RETURN ` + documentContentFields + `
ORDER BY coalesce(d.version_at, d.created_at) DESC, d.id DESC LIMIT 1`

// LookupDocumentContent reads the matching version, if any. Before decode
// both same-source and cross-name matches are useful. At admission only the
// cross-name shortcut remains; the cleaned hash handles same-source noops.
func (s *Store) LookupDocumentContent(ctx context.Context, in DocumentInput, matchSource bool) (*Document, error) {
	var matched *Document
	err := s.runReadTx(ctx, func(tx neo4j.ManagedTransaction) error {
		var err error
		matched, err = lookupDocumentContent(func(query string, params map[string]any) ([]*neo4j.Record, error) {
			return txRows(ctx, tx, query, params)
		}, in, matchSource)
		return err
	})
	return matched, err
}

func lookupDocumentContent(read documentContentRead, in DocumentInput, matchSource bool) (*Document, error) {
	if in.DecoderInputSHA256 == "" || in.Force || (!matchSource && in.Domain == "" && len(in.ProductRefs) == 0) {
		return nil, nil
	}
	identity := documentContentIdentity + " RETURN d.id AS id LIMIT 1"
	if matchSource {
		identity = documentContentVersions
	}
	versions, err := read(identity, map[string]any{"kind": in.Kind, "source": in.Source})
	if err != nil {
		return nil, err
	}
	if len(versions) != 0 {
		return matchingDocumentVersion(in, versions, matchSource), nil
	}

	domain := in.Domain
	if len(in.ProductRefs) > 0 {
		pin, err := productRefDomain(in.ProductRefs, read)
		if err != nil {
			return nil, err
		}
		if err := checkExplicitProductPin(in, pin); err != nil {
			return nil, err
		}
		if domain == "" && pin != "" {
			// A stale binding must be rejected before conversion just as a
			// missing binding is. A duplicate lookup never fences by writing.
			rows, err := read(`MATCH (:Domain {id:$id}) RETURN 1`, map[string]any{"id": pin})
			if err != nil {
				return nil, err
			}
			if len(rows) == 0 {
				return nil, missingProductRefDomain(pin)
			}
			domain = pin
		}
	}
	if domain == "" {
		return nil, nil
	}
	rows, err := read(documentContentCandidates, map[string]any{"domain": domain, "digest": in.DecoderInputSHA256})
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	if in.Kind == "url" {
		matches, err := matchesProductPageURL(read, domain, in.Source, in.FinalURL, in.RedirectURL)
		if err != nil || matches {
			return nil, err
		}
	}
	return recordToDocument(rows[0]), nil
}

func matchingDocumentVersion(in DocumentInput, rows []*neo4j.Record, matchSource bool) *Document {
	if !matchSource {
		return nil
	}
	var live *neo4j.Record
	for _, row := range rows {
		switch Status(getString(row, "status")) {
		case StatusFailed:
			return nil
		case StatusSuperseded:
			continue
		}
		if live == nil {
			live = row
		}
	}
	if live == nil || getString(live, "decoder_input_sha256") != in.DecoderInputSHA256 {
		return nil
	}
	return recordToDocument(live)
}

// SaveDocumentNoop applies a date update or legacy digest backfill only if
// the matching version is still live. The digest check also rechecks failed
// siblings. It can never publish a version without a spool payload.
func (s *Store) SaveDocumentNoop(ctx context.Context, in DocumentInput, id string) (bool, error) {
	var saved bool
	err := s.runWriteTxLocked(ctx, func(tx neo4j.ManagedTransaction) error {
		saved = false
		var doc *Document
		params := map[string]any{"kind": in.Kind, "source": in.Source}
		if in.Hash == "" {
			rows, err := txRows(ctx, tx, documentContentVersions, params)
			if err != nil {
				return err
			}
			doc = matchingDocumentVersion(in, rows, true)
		} else {
			const exact = `MATCH (d:Document {id:$id}) WHERE NOT d.status IN ['failed', 'superseded'] RETURN ` + documentContentFields
			rows, err := txRows(ctx, tx, exact, map[string]any{"id": DocumentID(in.Kind, in.Source, in.Hash)})
			if err != nil {
				return err
			}
			if len(rows) != 0 {
				doc = recordToDocument(rows[0])
			}
		}
		if doc == nil || doc.ID != id {
			return nil
		}
		if err := txFenceIngestDomain(ctx, tx, in); err != nil {
			return err
		}
		if err := txCheckIngestDomain(ctx, tx, in, id, doc.Domain, doc.Status); err != nil {
			return err
		}
		if err := txApplyDocumentNoop(ctx, tx, in, id, doc.ProductRefs, doc.RawDocumentDate, doc.DecoderInputSHA256); err != nil {
			return err
		}
		saved = true
		return nil
	})
	if err != nil {
		return false, fmt.Errorf("graph: update document noop: %w", err)
	}
	return saved, nil
}

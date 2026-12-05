package graph

import (
	"context"
	"errors"
	"fmt"

	"github.com/neo4j/neo4j-go-driver/v6/neo4j"
)

const documentContentFields = `d.id AS id, d.source_kind AS source_kind, d.source AS source,
       d.domain AS domain, d.status AS status, d.content_sha256 AS content_sha256,
       d.document_date AS raw_document_date, d.product_refs_raw AS product_refs_raw`

const documentContentIdentity = `
MATCH (d:Document {source_kind:$kind, source:$source})`

const documentContentVersions = documentContentIdentity + `
RETURN ` + documentContentFields + `
ORDER BY coalesce(d.version_at, d.created_at) DESC, d.id DESC`

const documentContentCandidates = `
MATCH (d:Document {content_sha256:$digest})
WHERE d.domain = $domain AND NOT d.status IN ['failed', 'superseded']
RETURN ` + documentContentFields + `
ORDER BY coalesce(d.version_at, d.created_at) DESC, d.id DESC LIMIT 1`

// LookupDocumentContent reads the matching version, if any. Before decode
// both same-source and cross-name matches are useful. At admission only the
// cross-name shortcut remains; the cleaned hash handles same-source noops.
func (s *Store) LookupDocumentContent(ctx context.Context, in DocumentInput, matchSource bool) (*Document, error) {
	var matched *Document
	err := s.WithDocumentContentCheck(ctx, in, func(in DocumentInput) error {
		return s.runReadTx(ctx, func(tx neo4j.ManagedTransaction) error {
			var err error
			matched, err = s.txLookupDocumentContent(ctx, tx, in, matchSource)
			return err
		})
	})
	return matched, err
}

func (s *Store) txLookupDocumentContent(ctx context.Context, tx neo4j.ManagedTransaction, in DocumentInput, matchSource bool) (*Document, error) {
	if in.ContentSHA256 == "" || in.Force || (!matchSource && in.Domain == "" && len(in.ProductRefs) == 0) {
		return nil, nil
	}
	read := func(query string, params map[string]any) ([]*neo4j.Record, error) {
		return txRows(ctx, tx, query, params)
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
	rows, err := read(documentContentCandidates, map[string]any{"domain": domain, "digest": in.ContentSHA256})
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	if in.Kind == "url" {
		matches, err := s.txMatchesDocumentProductPage(ctx, tx, in, domain)
		if err != nil || matches {
			return nil, err
		}
	}
	return recordToDocument(rows[0]), nil
}

// ErrDocumentContentCheck marks an unpublished upsert that needs a fresh
// product URL assessment before retrying admission.
var ErrDocumentContentCheck = errors.New("graph: product URL assessment unavailable")

type documentContentCheckNeeded struct{ domain string }

func (e *documentContentCheckNeeded) Error() string { return ErrDocumentContentCheck.Error() }
func (e *documentContentCheckNeeded) Unwrap() error { return ErrDocumentContentCheck }

type documentProductPageCheck struct {
	token   productLinkToken
	domain  string
	matches bool
}

// WithDocumentContentCheck retries a URL digest check whose catalog snapshot
// needs loading. Each attempt must release its locks and undo staged spool
// writes before returning ErrDocumentContentCheck.
func (s *Store) WithDocumentContentCheck(ctx context.Context, in DocumentInput, attempt func(DocumentInput) error) error {
	if in.Kind != "url" || in.ContentSHA256 == "" || in.Force || in.productPageCheck != nil {
		return attempt(in)
	}
	in.productPageCheck = &documentProductPageCheck{}
	for range 2 {
		err := attempt(in)
		var needed *documentContentCheckNeeded
		if !errors.As(err, &needed) {
			return err
		}
		index, err := s.LoadProductLinkIndex(ctx)
		if err != nil {
			return fmt.Errorf("%w: %w", ErrDocumentContentCheck, err)
		}
		if index.urlOff {
			// The exact detail lookup still works above the URL index cap.
			// Keep its equivalent scan out of the admission transaction.
			check := in.productPageCheck
			err := s.runReadTx(ctx, func(tx neo4j.ManagedTransaction) error {
				token, err := txProductLinkToken(ctx, tx)
				if err != nil {
					return err
				}
				links := canonicalProductPageURLs(in.Source, in.FinalURL, in.RedirectURL)
				matches, err := scanProductPageURLs(ctx, tx, needed.domain, links)
				*check = documentProductPageCheck{token: token, domain: needed.domain, matches: matches}
				return err
			})
			if err != nil {
				return fmt.Errorf("%w: %w", ErrDocumentContentCheck, err)
			}
		}
	}
	return attempt(in)
}

func (s *Store) txMatchesDocumentProductPage(ctx context.Context, tx neo4j.ManagedTransaction, in DocumentInput, domain string) (bool, error) {
	links := canonicalProductPageURLs(in.Source, in.FinalURL, in.RedirectURL)
	if links == [3]string{} {
		return false, nil
	}
	token, err := txProductLinkToken(ctx, tx)
	if err != nil {
		return false, err
	}
	if index := s.productLinks.indexAtToken(token); index != nil && !index.urlOff {
		for _, link := range links {
			if len(index.urlProductOwners(domain, link)) != 0 {
				return true, nil
			}
		}
		return false, nil
	}
	if check := in.productPageCheck; check != nil && check.domain == domain && check.token.equal(token) {
		return check.matches, nil
	}
	return false, &documentContentCheckNeeded{domain: domain}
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
	if live == nil || getString(live, "content_sha256") != in.ContentSHA256 {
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
		if err := txApplyDocumentNoop(ctx, tx, in, id, doc.ProductRefs, doc.RawDocumentDate, doc.ContentSHA256); err != nil {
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

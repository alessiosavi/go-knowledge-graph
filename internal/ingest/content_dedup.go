package ingest

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/alessiosavi/go-knowledge-graph/internal/graph"
)

func (p *Pipeline) beforeBinaryDecode(ctx context.Context, in Input, digest, redirectURL string) (Result, error) {
	kind, source, _, err := resolveIdentity(in, "")
	if err != nil {
		return Result{}, err
	}
	doc := graph.DocumentInput{
		Kind: kind, Source: source, FinalURL: in.URL, RedirectURL: redirectURL, DecoderInputSHA256: digest,
		Domain: in.Domain, DomainChosen: in.Domain != "", ProductRefs: in.Products, DocumentDate: in.DocumentDate,
	}
	matched, err := p.store.LookupDocumentContent(ctx, doc, true)
	if err != nil {
		return Result{}, fmt.Errorf("%w: %w", ErrStore, err)
	}
	if matched == nil {
		return Result{}, nil
	}
	if matched.SourceKind != kind || matched.Source != source {
		return p.contentDuplicate(doc, matched), nil
	}
	if err := p.checkAdmissionDomain(ctx, doc, matched); err != nil {
		return Result{}, err
	}
	res, err := existingSubmission(doc, matched)
	if err != nil {
		return Result{}, err
	}
	if !canNoopBeforeUpsert(matched, doc.DocumentDate, false) {
		lock := p.docLock(matched.ID)
		if !lock.TryLock() {
			return Result{}, ErrBusy
		}
		defer lock.Unlock()
		saved, err := p.store.SaveDocumentNoop(ctx, doc, matched.ID)
		if err != nil {
			return Result{}, fmt.Errorf("%w: %w", ErrStore, err)
		}
		if !saved {
			return Result{}, nil
		}
	}
	if p.metrics != nil {
		p.metrics.IngestDuplicate("same_source")
	}
	return res, nil
}

func (p *Pipeline) contentDuplicate(in graph.DocumentInput, doc *graph.Document) Result {
	res := Result{
		DocumentID: doc.ID, Noop: true,
		DuplicateOf: &Duplicate{ID: doc.ID, SourceKind: doc.SourceKind, Source: doc.Source, Domain: doc.Domain, Status: doc.Status},
	}
	if in.ProductRefs != nil && !slices.Equal(in.ProductRefs, doc.ProductRefs) {
		res.ProductsNotApplied = []string{}
		for _, ref := range in.ProductRefs {
			if !slices.Contains(doc.ProductRefs, ref) {
				res.ProductsNotApplied = append(res.ProductsNotApplied, ref)
			}
		}
		res.ProductsClearIgnored = len(in.ProductRefs) == 0
	}
	if p.metrics != nil {
		p.metrics.IngestDuplicate("cross_name")
	}
	return res
}

func (p *Pipeline) admissionDocument(ctx context.Context, id string, in graph.DocumentInput) (*graph.Document, error) {
	doc, err := p.store.Document(ctx, id)
	if err != nil && !errors.Is(err, graph.ErrNotFound) {
		return nil, fmt.Errorf("%w: %w", ErrStore, err)
	}
	return doc, p.checkAdmissionDomain(ctx, in, doc)
}

func existingSubmission(in graph.DocumentInput, doc *graph.Document) (Result, error) {
	if err := graph.CheckProductRefsNoop(in.ProductRefs, doc.ProductRefs); err != nil {
		return Result{}, err
	}
	return Result{DocumentID: doc.ID, Noop: true}, nil
}

func (p *Pipeline) admissionNoop(ctx context.Context, in graph.DocumentInput, doc *graph.Document) (Result, error) {
	if !canNoopBeforeUpsert(doc, in.DocumentDate, in.Force) {
		return Result{}, nil
	}
	res, err := existingSubmission(in, doc)
	if err != nil || in.DecoderInputSHA256 == "" || doc.DecoderInputSHA256 != "" {
		return res, err
	}
	// Backfilling only the digest is safe while a worker holds the document
	// lock. The graph operation rechecks that this version is still live.
	in.DocumentDate = ""
	saved, err := p.store.SaveDocumentNoop(ctx, in, doc.ID)
	if err != nil {
		return Result{}, fmt.Errorf("%w: %w", ErrStore, err)
	}
	if !saved {
		return Result{}, nil
	}
	return res, nil
}

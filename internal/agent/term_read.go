package agent

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"time"
	"unicode/utf8"

	"github.com/alessiosavi/go-knowledge-graph/internal/vocabulary"
)

type Scope = vocabulary.Scope
type Outcome = vocabulary.Outcome

const (
	TermNoProduct       Outcome = "no_product"
	TermRetrievalFailed Outcome = "retrieval_failed"

	termHitLimit        = 10
	termEligibleLimit   = 5
	termPassageLimit    = 1500
	previewExcerptLimit = 600
)

// Hit identifies a canonical product in catalogue rank order.
type Hit struct{ ID string }

type SearchFlags struct {
	ProductsError, MeaningError      string
	MeaningPartial, MeaningTruncated bool
	HitsOmitted                      int
}

type TermReader interface {
	vocabulary.EvidenceChecker
	SearchProducts(ctx context.Context, scope Scope, query string, limit int) ([]Hit, SearchFlags, error)
	ReadProduct(ctx context.Context, scope Scope, productID string) (TermProduct, error)
}

type TermProduct struct {
	CanonicalID string
	Record      vocabulary.ProductRecord
	Payload     json.RawMessage
}

type TermEvidence struct {
	Passages            []vocabulary.Passage
	Eligible            []TermProduct
	Query               string
	HitIDs, EligibleIDs []string
	Reason              string
}

// ReadTerm checks the entire applied term against current evidence. Only the
// chosen reading's passages and eligible product payloads are returned on a
// resolved turn.
func ReadTerm(ctx context.Context, r TermReader, scope Scope, d vocabulary.Decision, current string, budget time.Duration) (TermEvidence, Outcome, error) {
	if err := ctx.Err(); err != nil {
		return TermEvidence{}, TermRetrievalFailed, err
	}
	if d.Term == nil || d.Outcome == vocabulary.None {
		return TermEvidence{Reason: d.Reason}, vocabulary.None, nil
	}
	if budget <= 0 {
		return TermEvidence{Reason: "term_budget_exhausted"}, TermRetrievalFailed, nil
	}
	readCtx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	evidence, outcome, err := readAppliedTerm(readCtx, r, scope, d, current)
	if err := ctx.Err(); err != nil {
		return TermEvidence{}, TermRetrievalFailed, err
	}
	if err := readCtx.Err(); err != nil {
		return TermEvidence{}, TermRetrievalFailed, err
	}
	if errors.Is(err, vocabulary.ErrScopeUnavailable) {
		return TermEvidence{Reason: "vocabulary_evidence_missing"}, vocabulary.None, nil
	}
	return evidence, outcome, err
}

func readAppliedTerm(ctx context.Context, r TermReader, scope Scope, d vocabulary.Decision, current string) (TermEvidence, Outcome, error) {
	var evidence TermEvidence
	included := make(map[string]bool)
	for _, reading := range d.Term.Readings {
		for _, ref := range reading.Passages {
			passage, status, err := checkTermPassage(ctx, r, scope, ref)
			switch {
			case err != nil:
				return TermEvidence{}, TermRetrievalFailed, err
			case status != "verified":
				return TermEvidence{Reason: "vocabulary_evidence_missing"}, vocabulary.None, nil
			case utf8.RuneCount(passage.Text) > termPassageLimit:
				return TermEvidence{Reason: "term_evidence_too_large"}, vocabulary.None, nil
			}
			if (d.Outcome == vocabulary.Ask || d.Reading.ID == reading.ID) && !included[ref.ID] {
				evidence.Passages = append(evidence.Passages, passage)
				included[ref.ID] = true
			}
		}
		for _, check := range reading.Records {
			matches, err := checkTermRecord(ctx, r, scope, check)
			if err != nil {
				return TermEvidence{}, TermRetrievalFailed, err
			}
			if !matches {
				return TermEvidence{Reason: "vocabulary_evidence_missing"}, vocabulary.None, nil
			}
		}
	}
	if d.Outcome == vocabulary.Ask {
		return evidence, vocabulary.Ask, nil
	}

	evidence.Query = d.Reading.ProductQuery
	if d.PickSource == "current" {
		evidence.Query = current + " " + evidence.Query
	}
	products, err := readTermProducts(ctx, r, scope, evidence.Query)
	if err != nil {
		return TermEvidence{Query: evidence.Query}, TermRetrievalFailed, err
	}
	for _, product := range products {
		evidence.HitIDs = append(evidence.HitIDs, product.CanonicalID)
		if len(evidence.Eligible) < termEligibleLimit && d.Reading.Eligible(product.Record) {
			evidence.Eligible = append(evidence.Eligible, product)
			evidence.EligibleIDs = append(evidence.EligibleIDs, product.CanonicalID)
		}
	}
	if len(evidence.Eligible) == 0 {
		return evidence, TermNoProduct, nil
	}
	return evidence, vocabulary.Resolved, nil
}

func checkTermPassage(ctx context.Context, r vocabulary.EvidenceChecker, scope Scope, ref vocabulary.PassageRef) (vocabulary.Passage, string, error) {
	if err := ctx.Err(); err != nil {
		return vocabulary.Passage{}, "", err
	}
	p, err := r.Passage(ctx, scope, ref.ID)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return vocabulary.Passage{}, "", ctxErr
	}
	if errors.Is(err, vocabulary.ErrPassageNotFound) || (err == nil && p.ID != ref.ID) {
		return vocabulary.Passage{}, "missing_passage", nil
	}
	if err != nil {
		return vocabulary.Passage{}, "", err
	}
	p.Text = bytes.Clone(p.Text)
	p.SHA256 = fmt.Sprintf("%x", sha256.Sum256(p.Text))
	if p.SHA256 != ref.SHA256 {
		return p, "stale_passage", nil
	}
	return p, "verified", nil
}

func checkTermRecord(ctx context.Context, r vocabulary.EvidenceChecker, scope Scope, check vocabulary.RecordCheck) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	text, found, err := r.RecordText(ctx, scope, check.ProductID, check.TextKey)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return false, ctxErr
	}
	return found && text == check.TextValue, err
}

func readTermProducts(ctx context.Context, r TermReader, scope Scope, query string) ([]TermProduct, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	hits, flags, err := r.SearchProducts(ctx, scope, query, termHitLimit)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if flags.ProductsError != "" || flags.MeaningError != "" {
		return nil, fmt.Errorf("term product search failed (products=%q, meaning=%q)", flags.ProductsError, flags.MeaningError)
	}
	seen := make(map[string]bool, min(len(hits), termHitLimit))
	products := make([]TermProduct, 0, min(len(hits), termHitLimit))
	for _, hit := range hits {
		if hit.ID == "" || seen[hit.ID] {
			continue
		}
		if err := ctx.Err(); err != nil {
			return products, err
		}
		product, err := r.ReadProduct(ctx, scope, hit.ID)
		if ctxErr := ctx.Err(); ctxErr != nil {
			return products, ctxErr
		}
		if err != nil {
			return products, err
		}
		if product.CanonicalID != hit.ID {
			return products, errors.New("term product read returned a different canonical ID")
		}
		seen[hit.ID] = true
		products = append(products, product)
		if len(products) == termHitLimit {
			break
		}
	}
	return products, nil
}

type PreviewReport struct {
	Readings []PreviewReading
}

type PreviewReading struct {
	TermID, ReadingID, Query string
	Passages                 []PreviewPassage
	Records                  []PreviewRecord
	Hits                     []PreviewHit
}

type PreviewPassage struct {
	ID, Excerpt, ExpectedSHA256, SHA256, Status string
}

type PreviewRecord struct {
	ProductID, TextKey string
	Matches            bool
}

type PreviewHit struct {
	CanonicalID string
	Eligible    bool
	FailingRule string
}

// Preview checks each reading independently and runs R1 with its configured
// query, since there is no current request. Missing and stale evidence are
// reported alongside the other checks.
func Preview(ctx context.Context, r TermReader, scope Scope, v vocabulary.Vocabulary) (PreviewReport, error) {
	var report PreviewReport
	if scope.Domain == "" || scope.Store == "" || v.Domain != scope.Domain {
		return report, vocabulary.ErrScopeUnavailable
	}
	for _, term := range v.Terms {
		for _, reading := range term.Readings {
			result, err := previewReading(ctx, r, scope, term.ID, reading)
			report.Readings = append(report.Readings, result)
			if err != nil {
				return report, err
			}
		}
	}
	return report, ctx.Err()
}

func previewReading(ctx context.Context, r TermReader, scope Scope, termID string, reading vocabulary.Reading) (PreviewReading, error) {
	out := PreviewReading{TermID: termID, ReadingID: reading.ID, Query: reading.ProductQuery}
	for _, ref := range reading.Passages {
		p, status, err := checkTermPassage(ctx, r, scope, ref)
		if err != nil {
			return out, err
		}
		out.Passages = append(out.Passages, PreviewPassage{
			ID: ref.ID, Excerpt: truncateSearchRunes(string(p.Text), previewExcerptLimit),
			ExpectedSHA256: ref.SHA256, SHA256: p.SHA256, Status: status,
		})
	}
	for _, check := range reading.Records {
		matches, err := checkTermRecord(ctx, r, scope, check)
		if err != nil {
			return out, err
		}
		out.Records = append(out.Records, PreviewRecord{ProductID: check.ProductID, TextKey: check.TextKey, Matches: matches})
	}
	products, err := readTermProducts(ctx, r, scope, out.Query)
	for _, product := range products {
		missed := reading.EligibilityFailure(product.Record)
		out.Hits = append(out.Hits, PreviewHit{CanonicalID: product.CanonicalID, Eligible: missed == "", FailingRule: missed})
	}
	return out, err
}

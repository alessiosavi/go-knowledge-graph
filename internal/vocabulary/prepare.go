package vocabulary

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
)

const evidenceReadError = "evidence_read_error"

// Prepare verifies a validated vocabulary and retains only whole terms with
// current evidence for every reading.
func Prepare(ctx context.Context, v Vocabulary, digest string, stores StoreBinding, ev EvidenceChecker) (Active, Status) {
	status := Status{Domain: v.Domain, State: "off", Digest: digest, Disabled: []DisabledTerm{}}
	exists, bound, err := stores.DomainStores(ctx, v.Domain)
	if err != nil {
		logReadError(ctx, v.Domain, "store_binding", err)
		status.State = "error"
		return Active{}, status
	}
	if !exists || len(bound) != 1 || bound[0] == "" {
		return Active{}, status
	}
	scope := Scope{Domain: v.Domain, Store: bound[0]}
	terms := make([]Term, 0, len(v.Terms))
	for _, term := range v.Terms {
		if reason := termFailure(ctx, ev, scope, term); reason != "" {
			status.Disabled = append(status.Disabled, DisabledTerm{Term: term.ID, Reason: reason})
			if reason == evidenceReadError {
				status.State = "error"
			}
			continue
		}
		terms = append(terms, term)
	}
	if len(terms) == 0 {
		return Active{}, status
	}
	status.State = "on"
	v.Terms = terms
	return Active{Vocabulary: v, Scope: scope, Digest: digest}, status
}

func termFailure(ctx context.Context, ev EvidenceChecker, scope Scope, term Term) string {
	if err := ctx.Err(); err != nil {
		logReadError(ctx, scope.Domain, "term", err)
		return evidenceReadError
	}
	for _, reading := range term.Readings {
		for _, ref := range reading.Passages {
			passage, err := ev.Passage(ctx, scope, ref.ID)
			if errors.Is(err, ErrPassageNotFound) {
				return "missing_passage"
			}
			if err != nil {
				logReadError(ctx, scope.Domain, "passage", err)
				return evidenceReadError
			}
			if passage.ID != ref.ID {
				return "missing_passage"
			}
			if passage.SHA256 != ref.SHA256 {
				return "stale_passage"
			}
		}
		for _, check := range reading.Records {
			text, found, err := ev.RecordText(ctx, scope, check.ProductID, check.TextKey)
			if err != nil {
				logReadError(ctx, scope.Domain, "record_text", err)
				return evidenceReadError
			}
			if !found || text != check.TextValue {
				return "record_mismatch"
			}
		}
	}
	return ""
}

func logReadError(ctx context.Context, domain, operation string, err error) {
	// Adapter error messages can include private evidence and connection details.
	var cause string
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		cause = "deadline_exceeded"
	case errors.Is(err, context.Canceled):
		cause = "canceled"
	default:
		for next := errors.Unwrap(err); next != nil; next = errors.Unwrap(err) {
			err = next
		}
		cause = fmt.Sprintf("%T", err)
	}
	slog.ErrorContext(ctx, "vocabulary startup read failed", "domain", domain, "operation", operation, "cause", cause)
}

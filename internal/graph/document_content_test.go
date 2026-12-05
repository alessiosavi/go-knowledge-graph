package graph

import (
	"context"
	"regexp"
	"testing"
)

var documentProductScanPattern = regexp.MustCompile(`:Product\b`)

func TestDocumentContentProductPageUsesWarmIndex(t *testing.T) {
	f := newPushFixture(t)
	ctx := t.Context()
	const link = "https://push.test/implant-kit"
	f.snapshot(pushA, 1, "imported", pageLinkRecord(pushOne, link))
	target := addProductLinkDocument(t, f.store, DocumentInput{
		Kind: "file", Source: t.Name(), Domain: pushDomain, ContentSHA256: "digest-" + t.Name(),
	}, StatusDone)
	if err := f.store.WarmProductLinks(ctx); err != nil {
		t.Fatal(err)
	}
	count := countProductReadStatements(t, f.store)
	in := DocumentInput{
		Kind: "url", Source: "download", Domain: pushDomain, ContentSHA256: "digest-" + t.Name(),
		FinalURL: "https://PUSH.test/implant-kit/#detail",
	}
	for _, initial := range []bool{true, false} {
		if got, err := f.store.LookupDocumentContent(ctx, in, initial); err != nil || got != nil {
			t.Fatalf("matching URL (initial=%t) = %+v, %v, want exempt", initial, got, err)
		}
	}
	in.FinalURL = "https://push.test/another-kit"
	if got, err := f.store.LookupDocumentContent(ctx, in, false); err != nil || got == nil || got.ID != target {
		t.Fatalf("unmatched URL = %+v, %v, want duplicate of %s", got, err, target)
	}
	for _, query := range count.queries {
		if documentProductScanPattern.MatchString(query) {
			t.Errorf("warm content check queried catalog rows: %s", query)
		}
	}
}

func TestDocumentContentCappedProductPageCheckOutsideAdmission(t *testing.T) {
	f := newPushFixture(t)
	ctx := t.Context()
	const link = "https://push.test/implant-kit"
	f.snapshot(pushA, 1, "imported", pageLinkRecord(pushOne, link))
	target := addProductLinkDocument(t, f.store, DocumentInput{
		Kind: "file", Source: t.Name(), Domain: pushDomain, ContentSHA256: "digest-" + t.Name(),
	}, StatusDone)
	index, err := f.store.productLinks.load(ctx, f.store.readProductLinkToken, func(ctx context.Context) (productLinkSnapshot, error) {
		return f.store.buildProductLinkSnapshotWithLimit(ctx, maxProductMentionValues, 0)
	})
	if err != nil || !index.urlOff {
		t.Fatalf("expected a capped URL index, got %+v, %v", index, err)
	}
	count := countProductReadStatements(t, f.store)
	for _, tc := range []struct {
		url  string
		want string
	}{
		{url: link},
		{url: "https://push.test/another-kit", want: target},
	} {
		in := DocumentInput{Kind: "url", Source: tc.url, Domain: pushDomain, ContentSHA256: "digest-" + t.Name()}
		firstQuery := len(count.queries)
		var matched *Document
		err := f.store.WithDocumentContentCheck(ctx, in, func(in DocumentInput) error {
			firstAttemptQuery := len(count.queries)
			var err error
			matched, err = f.store.LookupDocumentContent(ctx, in, false)
			for _, query := range count.queries[firstAttemptQuery:] {
				if documentProductScanPattern.MatchString(query) {
					t.Errorf("catalog scan inside the admission attempt: %s", query)
				}
			}
			return err
		})
		got := ""
		if matched != nil {
			got = matched.ID
		}
		if err != nil || got != tc.want {
			t.Fatalf("capped lookup of %q = %q, %v, want %q", tc.url, got, err, tc.want)
		}
		var scans int
		for _, query := range count.queries[firstQuery:] {
			if documentProductScanPattern.MatchString(query) {
				scans++
			}
		}
		if scans != 1 {
			t.Errorf("capped lookup issued %d catalog queries, want one outside the admission attempt", scans)
		}
	}
}

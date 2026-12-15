package graph

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/alessiosavi/go-knowledge-graph/internal/productobs"
	"github.com/alessiosavi/go-knowledge-graph/internal/vocabulary"
	"github.com/neo4j/neo4j-go-driver/v6/neo4j"
)

const (
	vocabularyDomain = "fixture-domain"
	vocabularyStore  = "catalogue.invalid"
	vocabularyChunk  = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa-c0"
	vocabularyOwner  = vocabularyStore + ":sample"
	vocabularyKey    = "sample_property"
	vocabularyText   = "sample value"
)

type evidenceDriver struct {
	neo4j.Driver
	session evidenceSession
}

func (d evidenceDriver) NewSession(_ context.Context, cfg neo4j.SessionConfig) neo4j.Session {
	if cfg.AccessMode != neo4j.AccessModeRead {
		d.session.t.Fatal("vocabulary checks must open a read session")
	}
	return d.session
}

type evidenceSession struct {
	neo4j.Session
	t              *testing.T
	chunkText      string
	documentDomain string
	documentStatus string
	bindings       *[]string
	afterPassage   func()
}

func (s evidenceSession) Close(context.Context) error { return nil }

func (s evidenceSession) Run(_ context.Context, query string, p map[string]any, _ ...func(*neo4j.TransactionConfig)) (neo4j.Result, error) {
	bindings := []string{vocabularyStore}
	if s.bindings != nil {
		bindings = *s.bindings
	}
	if strings.Contains(query, "RETURN s.store AS store") {
		var records []*neo4j.Record
		for _, binding := range bindings {
			records = append(records, &neo4j.Record{Keys: []string{"store"}, Values: []any{binding}})
		}
		return chunkPageResult{records: records}, nil
	}
	if strings.Contains(query, "MATCH (binding:ProductStore {domain:$domain})") &&
		strings.Contains(query, "count(*) AS binding_count") &&
		strings.Contains(query, "min(binding.store) AS bound_store") &&
		strings.Contains(query, "binding_count = 1 AND bound_store = $store") {
		if len(bindings) != 1 || p["store"] != bindings[0] {
			return chunkPageResult{}, nil
		}
	}
	if strings.Contains(query, ":Chunk") {
		for _, required := range []string{"c.domain = $domain", "d.domain = $domain", "d.status = $done", "c.text AS text"} {
			if !strings.Contains(query, required) {
				s.t.Fatalf("passage read missing %q in %s", required, query)
			}
		}
		if p["id"] != vocabularyChunk || p["domain"] != vocabularyDomain || p["domain"] != s.documentDomain || p["store"] != vocabularyStore || p["done"] != s.documentStatus {
			return chunkPageResult{}, nil
		}
		if s.afterPassage != nil {
			s.afterPassage()
		}
		return chunkPageResult{records: []*neo4j.Record{{Keys: []string{"id", "text"}, Values: []any{vocabularyChunk, s.chunkText}}}}, nil
	}
	for _, required := range []string{"p.domain = $domain", "p.store = $store", "e.key = $key", "n.store = p.store"} {
		if !strings.Contains(query, required) {
			s.t.Fatalf("record read missing %q in %s", required, query)
		}
	}
	if p["key"] != vocabularyKey || p["domain"] != vocabularyDomain || p["store"] != vocabularyStore {
		return chunkPageResult{}, nil
	}
	ownerID := productobs.ProductID(vocabularyStore, vocabularyOwner)
	ownerProductID := vocabularyOwner
	variantID := productobs.ProductID(vocabularyStore, vocabularyStore+":variant")
	mismatchedID := productobs.ProductID(vocabularyStore, vocabularyStore+":mismatch")
	switch p["id"] {
	case ownerID:
	case variantID:
		if !strings.Contains(query, ":ProductVariant") {
			return chunkPageResult{}, nil
		}
	case mismatchedID:
		// A Product exists under the computed graph ID, but its source identity differs.
		ownerProductID = vocabularyStore + ":different"
	default:
		return chunkPageResult{}, nil
	}
	if p["product"] != "" && (strings.Contains(query, "p.product_id = $product") || strings.Contains(query, "coalesce(matched_variant.variant_id, p.product_id)")) {
		sourceID := ownerProductID
		if p["id"] == variantID && strings.Contains(query, "coalesce(matched_variant.variant_id, p.product_id)") {
			sourceID = vocabularyStore + ":variant"
		}
		if p["product"] != sourceID {
			return chunkPageResult{}, nil
		}
	}
	return chunkPageResult{records: []*neo4j.Record{{Keys: []string{"text"}, Values: []any{vocabularyText}}}}, nil
}

func TestVocabularyPassageReadsRawScopedText(t *testing.T) {
	// The stored bytes exceed get_chunks' 4 KiB clip and include leading whitespace.
	raw := " \n" + strings.Repeat("é", 2500) + "\nend \n"
	for _, tc := range []struct {
		name, scopeDomain, scopeStore, documentDomain, documentStatus string
		found                                                         bool
	}{
		{"raw", vocabularyDomain, vocabularyStore, vocabularyDomain, "done", true},
		{"outside_domain", "outside-domain", vocabularyStore, vocabularyDomain, "done", false},
		{"outside_store", vocabularyDomain, "outside.invalid", vocabularyDomain, "done", false},
		{"moved_owner", vocabularyDomain, vocabularyStore, "outside-domain", "done", false},
		{"superseded", vocabularyDomain, vocabularyStore, vocabularyDomain, "superseded", false},
		{"empty_scope", "", "", vocabularyDomain, "done", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &Store{driver: evidenceDriver{session: evidenceSession{
				t: t, chunkText: raw, documentDomain: tc.documentDomain, documentStatus: tc.documentStatus,
			}}}
			got, err := store.Passage(t.Context(), vocabulary.Scope{Domain: tc.scopeDomain, Store: tc.scopeStore}, vocabularyChunk)
			if !tc.found {
				if !errors.Is(err, vocabulary.ErrPassageNotFound) || got.ID != "" || len(got.Text) != 0 {
					t.Fatalf("outside passage = %+v, %v", got, err)
				}
				return
			}
			wantHash := fmt.Sprintf("%x", sha256.Sum256([]byte(raw)))
			if err != nil || got.ID != vocabularyChunk || string(got.Text) != raw || got.SHA256 != wantHash {
				t.Fatalf("passage = id %q, bytes %d, sha256 %s, err %v", got.ID, len(got.Text), got.SHA256, err)
			}
		})
	}
}

func TestVocabularyRecordTextIsScoped(t *testing.T) {
	store := &Store{driver: evidenceDriver{session: evidenceSession{t: t}}}
	for _, tc := range []struct {
		name, domain, store, productID, key string
		found                               bool
	}{
		{"record", vocabularyDomain, vocabularyStore, vocabularyOwner, vocabularyKey, true},
		{"canonical_graph_id", vocabularyDomain, vocabularyStore, productobs.ProductID(vocabularyStore, vocabularyOwner), vocabularyKey, true},
		{"outside_domain", "outside-domain", vocabularyStore, vocabularyOwner, vocabularyKey, false},
		{"outside_store", vocabularyDomain, "outside.invalid", vocabularyOwner, vocabularyKey, false},
		{"missing_key", vocabularyDomain, vocabularyStore, vocabularyOwner, "other_property", false},
		{"variant_id", vocabularyDomain, vocabularyStore, vocabularyStore + ":variant", vocabularyKey, false},
		{"variant_graph_id", vocabularyDomain, vocabularyStore, productobs.ProductID(vocabularyStore, vocabularyStore+":variant"), vocabularyKey, false},
		{"mismatched_id", vocabularyDomain, vocabularyStore, vocabularyStore + ":mismatch", vocabularyKey, false},
		{"unknown_id", vocabularyDomain, vocabularyStore, vocabularyStore + ":unknown", vocabularyKey, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, found, err := store.RecordText(t.Context(), vocabulary.Scope{Domain: tc.domain, Store: tc.store}, tc.productID, tc.key)
			if err != nil || found != tc.found || (found && got != vocabularyText) || (!found && got != "") {
				t.Fatalf("RecordText = %q, %t, %v", got, found, err)
			}
		})
	}
}

func TestVocabularyPrepareRejectsSecondBindingBetweenReads(t *testing.T) {
	for _, nextRead := range []string{"Passage", "RecordText"} {
		t.Run(nextRead, func(t *testing.T) {
			const raw = "source text"
			bindings := []string{vocabularyStore}
			store := &Store{driver: evidenceDriver{session: evidenceSession{
				t: t, chunkText: raw, documentDomain: vocabularyDomain, documentStatus: string(StatusDone), bindings: &bindings,
				afterPassage: func() { bindings = []string{vocabularyStore, "another.invalid"} },
			}}}
			passage := vocabulary.PassageRef{ID: vocabularyChunk, SHA256: fmt.Sprintf("%x", sha256.Sum256([]byte(raw)))}
			reading := vocabulary.Reading{Passages: []vocabulary.PassageRef{passage}}
			term := vocabulary.Term{ID: "fixture-term", Readings: []vocabulary.Reading{reading}}
			wantReason := "missing_passage"
			if nextRead == "Passage" {
				term.Readings = append(term.Readings, reading)
			} else {
				term.Readings[0].Records = []vocabulary.RecordCheck{{ProductID: vocabularyOwner, TextKey: vocabularyKey, TextValue: vocabularyText}}
				wantReason = "record_mismatch"
			}
			v := vocabulary.Vocabulary{Domain: vocabularyDomain, Terms: []vocabulary.Term{term}}
			active, status := vocabulary.Prepare(t.Context(), v, "file-digest", store, store)
			want := vocabulary.DisabledTerm{Term: term.ID, Reason: wantReason}
			if len(active.Terms) != 0 || status.State != "off" || len(status.Disabled) != 1 || status.Disabled[0] != want {
				t.Fatalf("Prepare = %+v, %+v, want the term disabled for %s", active, status, wantReason)
			}
		})
	}
}

func TestVocabularyPrepareRejectsBindingChangesBetweenTerms(t *testing.T) {
	const raw = "source text"
	bindings := []string{vocabularyStore}
	store := &Store{driver: evidenceDriver{session: evidenceSession{
		t: t, chunkText: raw, documentDomain: vocabularyDomain, documentStatus: string(StatusDone), bindings: &bindings,
		afterPassage: func() { bindings = []string{vocabularyStore, "another.invalid"} },
	}}}
	v := vocabulary.Vocabulary{Domain: vocabularyDomain, Version: 2}
	for _, name := range []string{"first", "second"} {
		v.Terms = append(v.Terms, vocabulary.Term{ID: name, Phrases: []string{name}, Readings: []vocabulary.Reading{{
			ID: "reading-" + name, Label: name, ProductQuery: "sample query", ProductTypeAny: []string{"sample type"},
			RequireAny: []string{"sample-token"}, Passages: []vocabulary.PassageRef{{
				ID: vocabularyChunk, SHA256: fmt.Sprintf("%x", sha256.Sum256([]byte(raw))),
			}},
		}}})
	}
	if err := vocabulary.Validate(v); err != nil {
		t.Fatal(err)
	}
	active, status := vocabulary.Prepare(t.Context(), v, "file-digest", store, store)
	if status.State != "off" || status.Reason != "binding_changed" || len(active.Terms) != 0 {
		t.Fatalf("two bindings at return: status=%+v, active terms=%d", status, len(active.Terms))
	}
}

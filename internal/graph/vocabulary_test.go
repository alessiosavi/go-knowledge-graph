package graph

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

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
	vocabularyDate   = "2024-01-02T00:00:00Z"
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
	query          func(string, map[string]any) []*neo4j.Record
}

func (s evidenceSession) Close(context.Context) error { return nil }

func (s evidenceSession) Run(_ context.Context, query string, p map[string]any, _ ...func(*neo4j.TransactionConfig)) (neo4j.Result, error) {
	if s.query != nil {
		return chunkPageResult{records: s.query(query, p)}, nil
	}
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
		for _, required := range []string{"c.domain = $domain", "d.domain = $domain", "d.status = $done", "c.text AS text",
			"d.title AS title", "d.source AS source", "d.source_kind AS source_kind", documentDateColumns("d")} {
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
		row := &neo4j.Record{
			Keys:   []string{"id", "doc_id", "seq", "text", "title", "source", "source_kind", "document_date", "document_date_source"},
			Values: []any{vocabularyChunk, "fixture-document", int64(7), s.chunkText, "Fixture manual", "manual.pdf", "file", vocabularyDate, "caller"},
		}
		return chunkPageResult{records: []*neo4j.Record{row}}, nil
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

func TestVocabularyReplacementPassagesReadOnly(t *testing.T) {
	const oldID = "11111111111111111111111111111111"
	const newID = "22222222222222222222222222222222"
	const outsideID = "33333333333333333333333333333333"
	const text = " \nreplacement passage\n "
	scope := vocabulary.Scope{Domain: vocabularyDomain, Store: vocabularyStore}
	for _, tc := range []struct {
		name        string
		passageID   string
		explicitIDs []string
		wantErr     string
	}{
		{name: "same identity", passageID: oldID + "-c3"},
		{name: "explicit", explicitIDs: []string{newID}},
		{name: "outside domain", explicitIDs: []string{newID, outsideID}, wantErr: outsideID},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reads := 0
			store := &Store{driver: evidenceDriver{session: evidenceSession{t: t, query: func(query string, params map[string]any) []*neo4j.Record {
				reads++
				for _, clause := range []string{"CREATE", "MERGE", "SET", "DELETE"} {
					if slices.Contains(strings.Fields(query), clause) {
						t.Fatalf("write clause %s in %s", clause, query)
					}
				}
				for _, clause := range []string{"binding_count = 1 AND bound_store = $store", "d.domain = $domain", "d.status = $done", "c.domain = $domain", "c.doc_id = d.id"} {
					if !strings.Contains(query, clause) {
						t.Fatalf("missing scoped filter %q in %s", clause, query)
					}
				}
				if params["domain"] != scope.Domain || params["store"] != scope.Store || params["done"] != string(StatusDone) {
					t.Fatalf("scope parameters: %v", params)
				}
				if tc.passageID != "" && (params["original"] != oldID ||
					!strings.Contains(query, "original.domain = $domain") ||
					!strings.Contains(query, "source_kind: original.source_kind, source: original.source")) {
					t.Fatalf("missing scoped source identity lookup: %s (%v)", query, params)
				}
				if len(tc.explicitIDs) > 0 && !slices.Equal(params["ids"].([]string), tc.explicitIDs) {
					t.Fatalf("explicit document IDs: %v", params)
				}
				return []*neo4j.Record{{Keys: []string{"document", "id", "text"}, Values: []any{newID, ChunkID(newID, 0), text}}}
			}}}}
			got, err := store.VocabularyReplacementPassages(t.Context(), scope, tc.passageID, tc.explicitIDs)
			if reads != 1 {
				t.Fatalf("reads=%d, want one scoped read", reads)
			}
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) || len(got) != 0 {
					t.Fatalf("outside document: got %+v, %v", got, err)
				}
				return
			}
			if err != nil || len(got) != 1 || got[0].ID != ChunkID(newID, 0) || string(got[0].Text) != text ||
				got[0].SHA256 != fmt.Sprintf("%x", sha256.Sum256([]byte(text))) {
				t.Fatalf("passages=%+v, err=%v", got, err)
			}
		})
	}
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
			if tc.found && (got.DocumentID != "fixture-document" || got.Seq != 7) {
				t.Fatalf("passage metadata was not read with its text: %+v", got)
			}
			if !tc.found {
				if !errors.Is(err, vocabulary.ErrPassageNotFound) || got.ID != "" || len(got.Text) != 0 {
					t.Fatalf("outside passage = %+v, %v", got, err)
				}
				return
			}
			if got.DocumentTitle != "Fixture manual" || got.Source != "manual.pdf" || got.SourceKind != "file" ||
				got.DocumentDate == nil || got.DocumentDate.Format(time.RFC3339) != vocabularyDate ||
				got.DocumentDateSource == nil || *got.DocumentDateSource != "caller" {
				t.Errorf("document projection metadata was not read with the scoped passage: %+v", got)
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
			RequireAny: []string{"sample"}, Passages: []vocabulary.PassageRef{{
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

func TestVocabularyProductReadUsesOneScopedSnapshot(t *testing.T) {
	for _, tc := range []struct {
		name, productDomain, productStore string
		bindings                          []string
		wantErr                           error
	}{
		{"scoped", vocabularyDomain, vocabularyStore, []string{vocabularyStore}, nil},
		{"outside_domain", "fixture-other", vocabularyStore, []string{vocabularyStore}, ErrNotFound},
		{"outside_store", vocabularyDomain, "other.invalid", []string{vocabularyStore}, ErrNotFound},
		{"binding_changed", vocabularyDomain, vocabularyStore, []string{vocabularyStore, "other.invalid"}, vocabulary.ErrScopeUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spy := &vocabularyProductDriver{t: t, domain: tc.productDomain, store: tc.productStore, bindings: tc.bindings}
			s := &Store{driver: spy}
			scope := vocabulary.Scope{Domain: vocabularyDomain, Store: vocabularyStore}
			got, err := s.GetVocabularyProduct(t.Context(), scope, "fixture-owner")
			if !errors.Is(err, tc.wantErr) || spy.sessions != 1 || spy.transactions != 1 {
				t.Fatalf("read = %+v, %v; sessions=%d transactions=%d", got, err, spy.sessions, spy.transactions)
			}
			if tc.wantErr != nil {
				if got.ID != "" {
					t.Fatalf("failed read returned product: %+v", got)
				}
				return
			}
			if got.ID != "fixture-owner" || len(got.Features) != 46 || got.Features[45].Raw != "m:7" ||
				got.ProductTextFields == nil || len(got.Texts) != 0 ||
				len(got.Pages) != 1 || got.Pages[0].ChunkCount != 1 || len(got.Pages[0].ChunkIDs) != 1 ||
				got.Pages[0].ChunkIDs[0] != vocabularyChunk {
				t.Fatalf("snapshot = %+v", got)
			}
		})
	}
}

func TestVocabularyLinkedProductUsesCachedPageOwners(t *testing.T) {
	spy := &vocabularyProductDriver{
		t: t, domain: vocabularyDomain, store: vocabularyStore, bindings: []string{vocabularyStore},
		link: "https://fixture.invalid/products/linked-item.html",
	}
	s := &Store{driver: spy}
	s.productLinks.snapshot = productLinkSnapshot{
		token: productLinkToken{stores: []ProductMentionStore{{Store: vocabularyStore, Domain: vocabularyDomain}}},
		index: &ProductLinkIndex{pageOwners: map[string]map[string]string{vocabularyDomain: {"linked-item": "fixture-owner"}}},
	}
	scope := vocabulary.Scope{Domain: vocabularyDomain, Store: vocabularyStore}
	got, err := s.GetVocabularyProduct(t.Context(), scope, "fixture-owner")
	if err != nil || got.PagesPartial != "" || got.PagesMissing || len(got.Pages) != 2 {
		t.Fatalf("pages=%+v partial=%q missing=%t err=%v", got.Pages, got.PagesPartial, got.PagesMissing, err)
	}
	direct, linked := got.Pages[0], got.Pages[1]
	if direct.ID != "fixture-doc" || !slices.Equal(direct.Via, []string{productViaRef}) ||
		direct.ChunkCount != 1 || !slices.Equal(direct.ChunkIDs, []string{vocabularyChunk}) {
		t.Fatalf("direct page = %+v", direct)
	}
	if linked.ID != "linked-doc" || !slices.Equal(linked.Via, []string{productViaPage}) ||
		linked.ChunkCount != 1 || !slices.Equal(linked.ChunkIDs, []string{"linked-chunk"}) {
		t.Fatalf("linked page = %+v", linked)
	}
}

type vocabularyProductDriver struct {
	neo4j.Driver
	t                      *testing.T
	domain, store          string
	link                   string
	bindings               []string
	sessions, transactions int
}

func (d *vocabularyProductDriver) NewSession(_ context.Context, cfg neo4j.SessionConfig) neo4j.Session {
	d.sessions++
	if cfg.AccessMode != neo4j.AccessModeRead {
		d.t.Fatal("vocabulary product opened a write session")
	}
	return vocabularyProductSession{spy: d}
}

type vocabularyProductSession struct {
	neo4j.Session
	spy *vocabularyProductDriver
}

func (s vocabularyProductSession) BeginTransaction(context.Context, ...func(*neo4j.TransactionConfig)) (neo4j.ExplicitTransaction, error) {
	s.spy.transactions++
	return vocabularyProductTx{spy: s.spy}, nil
}

func (vocabularyProductSession) Close(context.Context) error { return nil }

type vocabularyProductTx struct {
	neo4j.ExplicitTransaction
	spy *vocabularyProductDriver
}

func (tx vocabularyProductTx) Run(ctx context.Context, query string, p map[string]any) (neo4j.Result, error) {
	result := &vocabularyProductRows{}
	switch query {
	case vocabularySingleStore + "RETURN bound_store":
		if len(tx.spy.bindings) == 1 && p["domain"] == vocabularyDomain && p["store"] == tx.spy.bindings[0] {
			result.records = []*neo4j.Record{{Keys: []string{"bound_store"}, Values: []any{tx.spy.bindings[0]}}}
		}
	case getScopedProductQuery:
		if !strings.Contains(query, "p.domain = $seed_domain") || !strings.Contains(query, "p.store = $seed_store") {
			tx.spy.t.Fatal("product read is missing its exact domain or store predicate")
		}
		if p["seed_domain"] == tx.spy.domain && p["seed_store"] == tx.spy.store && p["id"] == "fixture-owner" {
			for i := 0; i < 46; i++ {
				raw := "fixture"
				if i == 45 {
					raw = "m:7"
				}
				result.records = append(result.records, &neo4j.Record{
					Keys: []string{"product", "feature", "edge", "page_domain", "has_variants", "selected_variant"},
					Values: []any{
						map[string]any{"id": "fixture-owner", "domain": tx.spy.domain, "store": tx.spy.store, "link": tx.spy.link},
						map[string]any{"id": fmt.Sprintf("feature-%d", i)}, map[string]any{"raw": raw, "release_id": "fixture-release"},
						tx.spy.domain, false, "",
					},
				})
			}
		}
	case getProductTextsMatch + " RETURN count(e) AS total":
		result.records = []*neo4j.Record{{Keys: []string{"total"}, Values: []any{int64(0)}}}
	case productRefPagesQuery:
		if p["scope"] != vocabularyDomain {
			tx.spy.t.Fatal("product page lookup left the domain")
		}
		result.records = []*neo4j.Record{{
			Keys:   []string{"id", "title", "source", "source_kind"},
			Values: []any{"fixture-doc", "fixture page", "fixture/page", "sample"},
		}}
	case productPagesQuery:
		if p["domain"] != vocabularyDomain {
			tx.spy.t.Fatal("direct URL lookup left the domain")
		}
	case productStoresMatch + "\nRETURN m.value AS release, coalesce(m.activation_seq, 0) AS activation_seq, " +
		mentionStoreColumns + "\nORDER BY s.store":
		result.records = []*neo4j.Record{{
			Keys: []string{"store", "domain"}, Values: []any{tx.spy.store, tx.spy.domain},
		}}
	case productPageCandidatesQuery:
		deadline, ok := ctx.Deadline()
		if p["domain"] != vocabularyDomain || !ok || time.Until(deadline) > time.Second {
			tx.spy.t.Fatalf("candidate query scope=%v deadline=%v", p["domain"], deadline)
		}
		result.records = []*neo4j.Record{
			{Keys: []string{"id", "source"}, Values: []any{"other-doc", "fixtures/other-item"}},
			{Keys: []string{"id", "source"}, Values: []any{"linked-doc", "fixtures/linked-item"}},
		}
	case productPageDetailsQuery:
		if ids, _ := p["ids"].([]string); !slices.Equal(ids, []string{"linked-doc"}) {
			tx.spy.t.Fatalf("candidate IDs = %v", p["ids"])
		}
		result.records = []*neo4j.Record{{
			Keys:   []string{"id", "title", "source", "source_kind"},
			Values: []any{"linked-doc", "linked page", "fixtures/linked-item", "file"},
		}}
	case productPageChunksQuery:
		for _, id := range p["ids"].([]string) {
			chunk := vocabularyChunk
			if id == "linked-doc" {
				chunk = "linked-chunk"
			}
			result.records = append(result.records, &neo4j.Record{
				Keys: []string{"id", "chunk_id", "seq"}, Values: []any{id, chunk, int64(0)},
			})
		}
	default:
		tx.spy.t.Fatalf("unexpected operation in vocabulary snapshot: %s", query)
	}
	return result, nil
}

type vocabularyProductRows struct {
	neo4j.Result
	records []*neo4j.Record
	visited int
}

func (r *vocabularyProductRows) Next(context.Context) bool {
	if r.visited == len(r.records) {
		return false
	}
	r.visited++
	return true
}

func (r *vocabularyProductRows) Record() *neo4j.Record { return r.records[r.visited-1] }
func (*vocabularyProductRows) Err() error              { return nil }
func (r *vocabularyProductRows) Collect(context.Context) ([]*neo4j.Record, error) {
	return r.records, nil
}

func (*vocabularyProductRows) Consume(context.Context) (neo4j.ResultSummary, error) {
	return nil, nil
}

func (vocabularyProductTx) Commit(context.Context) error { return nil }
func (vocabularyProductTx) Close(context.Context) error  { return nil }

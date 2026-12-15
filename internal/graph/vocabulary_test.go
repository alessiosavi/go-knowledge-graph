package graph

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/alessiosavi/go-knowledge-graph/internal/vocabulary"
	"github.com/neo4j/neo4j-go-driver/v6/neo4j"
)

const (
	vocabularyDomain = "fixture-domain"
	vocabularyStore  = "catalogue.invalid"
	vocabularyChunk  = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa-c0"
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
	recordText     string
}

func (s evidenceSession) Close(context.Context) error { return nil }

func (s evidenceSession) Run(_ context.Context, query string, p map[string]any, _ ...func(*neo4j.TransactionConfig)) (neo4j.Result, error) {
	if strings.Contains(query, ":Chunk") {
		for _, required := range []string{"store:$store", "c.domain = $domain", "d.domain = $domain", "d.status = $done", "c.text AS text"} {
			if !strings.Contains(query, required) {
				s.t.Fatalf("passage read missing %q in %s", required, query)
			}
		}
		if p["id"] != vocabularyChunk || p["domain"] != vocabularyDomain || p["domain"] != s.documentDomain || p["store"] != vocabularyStore || p["done"] != s.documentStatus {
			return chunkPageResult{}, nil
		}
		return chunkPageResult{records: []*neo4j.Record{{Keys: []string{"id", "text"}, Values: []any{vocabularyChunk, s.chunkText}}}}, nil
	}
	for _, required := range []string{"p.domain = $domain", "p.store = $store", "e.key = $key", "n.store = p.store"} {
		if !strings.Contains(query, required) {
			s.t.Fatalf("record read missing %q in %s", required, query)
		}
	}
	if p["key"] != "sample_property" || p["domain"] != vocabularyDomain || p["store"] != vocabularyStore {
		return chunkPageResult{}, nil
	}
	return chunkPageResult{records: []*neo4j.Record{{Keys: []string{"text"}, Values: []any{s.recordText}}}}, nil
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
	store := &Store{driver: evidenceDriver{session: evidenceSession{t: t, recordText: "sample value"}}}
	for _, tc := range []struct {
		name, domain, store, key string
		found                    bool
	}{
		{"record", vocabularyDomain, vocabularyStore, "sample_property", true},
		{"outside_domain", "outside-domain", vocabularyStore, "sample_property", false},
		{"outside_store", vocabularyDomain, "outside.invalid", "sample_property", false},
		{"missing_key", vocabularyDomain, vocabularyStore, "other_property", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, found, err := store.RecordText(t.Context(), vocabulary.Scope{Domain: tc.domain, Store: tc.store}, vocabularyStore+":sample", tc.key)
			if err != nil || found != tc.found || (found && got != "sample value") || (!found && got != "") {
				t.Fatalf("RecordText = %q, %t, %v", got, found, err)
			}
		})
	}
}

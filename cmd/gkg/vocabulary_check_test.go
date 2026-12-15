package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/alessiosavi/go-knowledge-graph/internal/agent"
	"github.com/alessiosavi/go-knowledge-graph/internal/config"
	"github.com/alessiosavi/go-knowledge-graph/internal/search"
	"github.com/alessiosavi/go-knowledge-graph/internal/vocabulary"
)

func TestVocabularyCommand(t *testing.T) {
	var out, stderr bytes.Buffer
	if code := run([]string{"vocabulary", "check", "--help"}, &out, &stderr); code != 0 {
		t.Fatalf("help exit=%d, stderr=%s", code, stderr.String())
	}
	if !strings.Contains(stderr.String(), "--replacement-document") {
		t.Fatalf("help missing replacement flag: %s", stderr.String())
	}
	for _, args := range [][]string{{"check"}, {"check", "--file", "prepared.json", "--domain", "Invalid"}, {"check", "--file", "prepared.json", "--domain", "fixture", "--replacement-document", ""}} {
		out.Reset()
		stderr.Reset()
		if code := run(append([]string{"vocabulary"}, args...), &out, &stderr); code != 2 {
			t.Errorf("%v: exit=%d, stderr=%s", args, code, stderr.String())
		}
	}
}

const (
	checkDomain = "fixture"
	oldDoc      = "11111111111111111111111111111111"
	newDoc      = "22222222222222222222222222222222"
	otherDoc    = "33333333333333333333333333333333"
	foreignDoc  = "44444444444444444444444444444444"
	checkRecord = "55555555555555555555555555555555"
)

func TestVocabularyCheckDisabledEmbedder(t *testing.T) {
	var cfg config.Config
	cfg.Embedder.Enabled = false
	cfg.ProductText.Search = true
	counter, queryEmbedder, err := newVocabularyCheckEmbedding(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if counter.embedder != nil || queryEmbedder != nil {
		t.Fatalf("disabled embedder was built or wired: provider=%T, query embedder=%T", counter.embedder, queryEmbedder)
	}
	if status := search.ProductMeaningAvailability(cfg.ProductText.Search, queryEmbedder); status != "unavailable" {
		t.Errorf("meaning search status = %q, want unavailable", status)
	}
}

func TestVocabularyCheckGolden(t *testing.T) {
	const approved = "approved sample"
	const current = "updated sample"
	const other = "independent sample"
	longText := strings.Repeat("é", 600) + "clipped text"
	oversizedText := strings.Repeat("é", 1501)
	oversizedHash := checkDigest(oversizedText)
	approvedHash := checkDigest(approved)
	stableReading := checkReading("reading-b", "secondary query", otherDoc+"-c0", other)
	staleReading := checkReading("reading-a", "primary query", newDoc+"-c0", approved)
	staleReading.Passages = append(staleReading.Passages, vocabulary.PassageRef{ID: oldDoc + "-c0", SHA256: approvedHash})
	verified := func(id, text string) string {
		digest := checkDigest(text)
		return fmt.Sprintf("    passage %s status=verified expected_sha256=%s sha256=%s excerpt=%q\n", id, digest, digest, text)
	}
	missing := "    passage " + oldDoc + "-c0 status=missing_passage expected_sha256=" + approvedHash + "\n"
	stale := fmt.Sprintf("    passage %s-c0 status=stale_passage expected_sha256=%s sha256=%s excerpt=%q\n", newDoc, approvedHash, checkDigest(current), current)
	candidate := func(id, text, excerpt string) string {
		return fmt.Sprintf("      chunk %s sha256=%s excerpt=%q\n", id, checkDigest(text), excerpt)
	}
	primary := "  term \"term-a\" reading \"reading-a\" query \"primary query\"\n"
	primaryHits := "    record \"" + checkRecord + "\" key=\"fixture_key\" matches=true\n" +
		"    hit \"fixture-pass\" eligible=true\n" +
		"    hit \"fixture-fail\" eligible=false failing_rule=require_any\n"
	secondary := "  term \"term-b\" reading \"reading-b\" query \"secondary query\"\n" +
		verified(otherDoc+"-c0", other)
	candidates := func(id string) string { return "    replacements for " + id + ":\n" }

	for _, tc := range []struct {
		name        string
		documents   map[string]checkDocument
		primary     vocabulary.Reading
		explicitIDs []string
		onlyPrimary bool
		disabled    string
		preview     string
		stderr      string
		queryCount  int
	}{
		{
			name: "pass",
			documents: map[string]checkDocument{
				oldDoc: {checkDomain, "first", true, []string{approved}},
			},
			primary:    checkReading("reading-a", "primary query", oldDoc+"-c0", approved),
			preview:    primary + verified(oldDoc+"-c0", approved) + primaryHits + secondary,
			queryCount: 2,
		},
		{
			name: "oversized passage",
			documents: map[string]checkDocument{
				oldDoc: {checkDomain, "first", true, []string{oversizedText}},
			},
			primary: checkReading("reading-a", "primary query", oldDoc+"-c0", oversizedText),
			preview: primary + fmt.Sprintf("    passage %s-c0 status=verified expected_sha256=%s size=too_large sha256=%s excerpt=%q\n",
				oldDoc, oversizedHash, oversizedHash, strings.Repeat("é", 600)) + primaryHits + secondary,
			stderr:     "gkg vocabulary check: one or more passages exceed the runtime size limit\n",
			queryCount: 2,
		},
		{
			name: "stale and superseded",
			documents: map[string]checkDocument{
				oldDoc:     {checkDomain, "first", false, nil},
				newDoc:     {checkDomain, "first", true, []string{current}},
				foreignDoc: {"fixture-other", "first", true, []string{"outside evidence"}},
			},
			primary:  staleReading,
			disabled: `{"term":"term-a","reason":"stale_passage"}`,
			preview: primary + stale + candidates(newDoc+"-c0") + candidate(newDoc+"-c0", current, current) +
				missing + candidates(oldDoc+"-c0") + candidate(newDoc+"-c0", current, current) + primaryHits + secondary,
			stderr:     "gkg vocabulary check: one or more terms are disabled\n",
			queryCount: 2,
		},
		{
			name: "hard deleted with explicit replacements",
			documents: map[string]checkDocument{
				newDoc: {checkDomain, "different", true, []string{longText}},
			},
			primary:     checkReading("reading-a", "primary query", oldDoc+"-c0", approved),
			explicitIDs: []string{newDoc, otherDoc, newDoc},
			onlyPrimary: true,
			disabled:    `{"term":"term-a","reason":"missing_passage"}`,
			preview: primary + missing + candidates(oldDoc+"-c0") + candidate(newDoc+"-c0", longText, strings.Repeat("é", 300)) +
				candidate(otherDoc+"-c0", other, other) + primaryHits,
			stderr:     "gkg vocabulary check: one or more terms are disabled\n",
			queryCount: 1,
		},
		{
			name: "foreign replacement rejected",
			documents: map[string]checkDocument{
				oldDoc:     {checkDomain, "first", true, []string{approved}},
				foreignDoc: {"fixture-other", "first", true, []string{"outside evidence"}},
			},
			primary:     checkReading("reading-a", "primary query", oldDoc+"-c0", approved),
			explicitIDs: []string{oldDoc, foreignDoc},
			stderr:      fmt.Sprintf("gkg vocabulary check: replacement document %q is not ready in the requested domain\n", foreignDoc),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reading := tc.primary
			reading.Records = []vocabulary.RecordCheck{{ProductID: checkRecord, TextKey: "fixture_key", TextValue: "reference value"}}
			v := vocabulary.Vocabulary{Domain: checkDomain, Version: 2, Terms: []vocabulary.Term{
				{ID: "term-a", Phrases: []string{"phrase-a"}, Readings: []vocabulary.Reading{reading}},
			}}
			state := "off"
			if !tc.onlyPrimary {
				v.Terms = append(v.Terms, vocabulary.Term{ID: "term-b", Phrases: []string{"phrase-b"}, Readings: []vocabulary.Reading{stableReading}})
				state = "on"
			}
			raw, err := json.MarshalIndent(v, "", "  ")
			if err != nil {
				t.Fatal(err)
			}
			raw = append(raw, '\n')
			path := filepath.Join(t.TempDir(), "arbitrary filename.json")
			if err := os.WriteFile(path, raw, 0600); err != nil {
				t.Fatal(err)
			}
			tc.documents[otherDoc] = checkDocument{checkDomain, "second", true, []string{other}}
			embedder := &fixtureVocabularyEmbedder{}
			counter := &vocabularyCheckEmbedder{embedder: embedder}
			store := &checkStoreSpy{documents: tc.documents, embedder: counter}
			var out, stderr bytes.Buffer
			args := []string{"--file", path, "--domain", checkDomain}
			for _, id := range tc.explicitIDs {
				args = append(args, "--replacement-document", id)
			}
			code := runVocabularyCheck(args, &out, &stderr, func(context.Context) (vocabularyCheckBackend, error) {
				return vocabularyCheckBackend{store: store, reader: store, embedder: counter, close: func() {}}, nil
			})
			wantCode := 0
			if tc.stderr != "" {
				wantCode = 1
			}
			if code != wantCode || stderr.String() != tc.stderr {
				t.Errorf("exit=%d, stderr=%q; want exit=%d, stderr=%q", code, stderr.String(), wantCode, tc.stderr)
			}
			hash := checkDigest(string(raw))
			want := "sha256: " + hash + "\n" +
				fmt.Sprintf(`Prepare: {"domain":"fixture","state":"%s","digest":"%s","disabled":[%s]}`, state, hash, tc.disabled) + "\n"
			if tc.preview != "" {
				want += "Preview:\n" + tc.preview
			}
			want += fmt.Sprintf("Cost: query embedding calls=%d, chat calls=0; USD: not estimated (no published embedding rate in the repo)\n", tc.queryCount)
			if out.String() != want {
				t.Errorf("stdout:\n%s\nwant:\n%s", out.String(), want)
			}
			if store.writes != 0 || len(embedder.queries) != tc.queryCount {
				t.Errorf("graph writes=%d and embeddings=%v, want zero writes and %d embeddings", store.writes, embedder.queries, tc.queryCount)
			}
			if store.warmed != (tc.queryCount != 0) {
				t.Errorf("catalogue cache warmed=%t, want %t", store.warmed, tc.queryCount != 0)
			}
		})
	}
}

func checkReading(id, query, passageID, approved string) vocabulary.Reading {
	return vocabulary.Reading{
		ID: id, Label: "sample label", ProductQuery: query,
		ProductTypeAny: []string{"fixture type"}, RequireAny: []string{"mark"},
		Passages: []vocabulary.PassageRef{{ID: passageID, SHA256: checkDigest(approved)}},
	}
}

func checkDigest(text string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(text)))
}

type fixtureVocabularyEmbedder struct{ queries []string }

func (e *fixtureVocabularyEmbedder) Space() string { return "fixture-space" }

func (e *fixtureVocabularyEmbedder) EmbedQuery(_ context.Context, query string) ([]float64, error) {
	e.queries = append(e.queries, query)
	return []float64{1}, nil
}

type checkDocument struct {
	domain, source string
	ready          bool
	texts          []string
}

type checkStoreSpy struct {
	documents map[string]checkDocument
	embedder  *vocabularyCheckEmbedder
	writes    int
	warmed    bool
}

func (s *checkStoreSpy) Bootstrap(context.Context) error {
	s.writes++
	return nil
}

func (s *checkStoreSpy) WarmProductLinks(context.Context) error {
	s.warmed = true
	return nil
}

var checkScope = vocabulary.Scope{Domain: checkDomain, Store: "fixture-binding"}

func (s *checkStoreSpy) DomainStores(_ context.Context, domain string) (bool, []string, error) {
	return domain == checkScope.Domain, []string{checkScope.Store}, nil
}

func (s *checkStoreSpy) Passage(_ context.Context, scope vocabulary.Scope, id string) (vocabulary.Passage, error) {
	for docID, doc := range s.documents {
		if !doc.ready || doc.domain != scope.Domain || scope != checkScope {
			continue
		}
		for i, text := range doc.texts {
			if fmt.Sprintf("%s-c%d", docID, i) == id {
				return vocabulary.Passage{ID: id, Text: []byte(text), SHA256: checkDigest(text)}, nil
			}
		}
	}
	return vocabulary.Passage{}, vocabulary.ErrPassageNotFound
}

func (s *checkStoreSpy) RecordText(_ context.Context, scope vocabulary.Scope, productID, key string) (string, bool, error) {
	return "reference value", scope == checkScope && productID == checkRecord && key == "fixture_key", nil
}

func (s *checkStoreSpy) SearchProducts(ctx context.Context, scope vocabulary.Scope, query string, _ int) ([]agent.Hit, agent.SearchFlags, error) {
	if scope != checkScope {
		return nil, agent.SearchFlags{}, vocabulary.ErrScopeUnavailable
	}
	if !s.warmed {
		return nil, agent.SearchFlags{ProductsError: "timeout"}, nil
	}
	if _, err := s.embedder.EmbedQuery(ctx, query); err != nil {
		return nil, agent.SearchFlags{}, err
	}
	if query == "secondary query" {
		return nil, agent.SearchFlags{}, nil
	}
	return []agent.Hit{{ID: "fixture-pass"}, {ID: "fixture-fail"}}, agent.SearchFlags{}, nil
}

func (s *checkStoreSpy) ReadProduct(_ context.Context, scope vocabulary.Scope, id string) (agent.TermProduct, error) {
	if scope != checkScope {
		return agent.TermProduct{}, vocabulary.ErrScopeUnavailable
	}
	title := "fixture"
	if id == "fixture-pass" {
		title = "mark"
	}
	return agent.TermProduct{CanonicalID: id, Record: vocabulary.ProductRecord{Category: "fixture type", Title: title}}, nil
}

func (s *checkStoreSpy) VocabularyReplacementPassages(_ context.Context, scope vocabulary.Scope, passageID string, ids []string) ([]vocabulary.Passage, error) {
	if scope != checkScope {
		return nil, vocabulary.ErrScopeUnavailable
	}
	if len(ids) == 0 {
		docID, _, _ := strings.Cut(passageID, "-c")
		original, ok := s.documents[docID]
		if !ok || original.domain != scope.Domain {
			return nil, nil
		}
		for id, doc := range s.documents {
			if doc.ready && doc.domain == scope.Domain && doc.source == original.source {
				ids = append(ids, id)
			}
		}
		slices.Sort(ids)
	}
	var passages []vocabulary.Passage
	for _, id := range ids {
		doc := s.documents[id]
		if !doc.ready || doc.domain != scope.Domain {
			return nil, fmt.Errorf("replacement document %q is not ready in the requested domain", id)
		}
		for i, text := range doc.texts {
			passages = append(passages, vocabulary.Passage{ID: fmt.Sprintf("%s-c%d", id, i), Text: []byte(text), SHA256: checkDigest(text)})
		}
	}
	return passages, nil
}

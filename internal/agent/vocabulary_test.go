package agent

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/alessiosavi/go-knowledge-graph/internal/config"
	"github.com/alessiosavi/go-knowledge-graph/internal/vocabulary"
)

type startupEvidence struct {
	reads int
}

func (*startupEvidence) DomainStores(_ context.Context, domain string) (bool, []string, error) {
	if domain == "fixture-multi" {
		return true, []string{"fixture.invalid", "second.invalid"}, nil
	}
	return true, []string{"fixture.invalid"}, nil
}

func (s *startupEvidence) Passage(_ context.Context, scope vocabulary.Scope, id string) (vocabulary.Passage, error) {
	s.reads++
	if scope != (vocabulary.Scope{Domain: "fixture-primary", Store: "fixture.invalid"}) {
		return vocabulary.Passage{}, vocabulary.ErrPassageNotFound
	}
	text := []byte("sample text")
	return vocabulary.Passage{ID: id, Text: text, SHA256: fmt.Sprintf("%x", sha256.Sum256(text))}, nil
}

func (*startupEvidence) RecordText(context.Context, vocabulary.Scope, string, string) (string, bool, error) {
	return "", false, nil
}

func TestVocabularyStartupStatus(t *testing.T) {
	dir := t.TempDir()
	const template = `{
  "domain": %q, "version": 2, "locale": "en", "terms": [{
    "id": "sample-term", "phrases": ["sample term"], "readings": [{
      "id": "sample-reading", "label": "Sample label", "product_query": "sample query",
      "product_type_any": ["sample type"], "require_any": ["sample"],
      "passages": [{"id": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa-c1", "sha256": "%x"}]
    }]
  }]
}
`
	digest := sha256.Sum256([]byte("sample text"))
	files := map[string][]byte{
		"fixture-primary": []byte(fmt.Sprintf(template, "fixture-primary", digest)),
		"fixture-multi":   []byte(fmt.Sprintf(template, "fixture-multi", digest)),
		"fixture-bad":     []byte(`{`),
	}
	for domain, raw := range files {
		if err := os.WriteFile(filepath.Join(dir, domain+".json"), raw, 0600); err != nil {
			t.Fatal(err)
		}
	}
	ev := &startupEvidence{}
	startup := LoadVocabulary(t.Context(), dir, ev, ev)
	if ev.reads != 1 {
		t.Fatalf("startup evidence reads = %d, want one", ev.reads)
	}
	// Eval server construction and status both use the already-prepared snapshot.
	for domain := range files {
		if err := os.Remove(filepath.Join(dir, domain+".json")); err != nil {
			t.Fatal(err)
		}
	}
	s := NewEvalServer(config.Config{}, nil, nil, WithEvalVocabulary(startup))
	got := vocabularyStatusJSON(t, s)
	want := fmt.Sprintf(`{"state":"on","domains":[{"domain":"fixture-bad","state":"error","digest":"%x","disabled":[]},{"domain":"fixture-multi","state":"off","digest":"%x","disabled":[]},{"domain":"fixture-primary","state":"on","digest":"%x","disabled":[]}]}`,
		sha256.Sum256(files["fixture-bad"]), sha256.Sum256(files["fixture-multi"]), sha256.Sum256(files["fixture-primary"]))
	if got != want || ev.reads != 1 {
		t.Fatalf("vocabulary status = %s, want %s (evidence reads = %d)", got, want, ev.reads)
	}
}

func TestVocabularyStartupDormant(t *testing.T) {
	for _, dir := range []string{t.TempDir(), filepath.Join(t.TempDir(), "absent")} {
		startup := LoadVocabulary(t.Context(), dir, nil, nil)
		s := NewServer(config.Config{}, nil, nil)
		s.SetVocabulary(startup)
		if got := vocabularyStatusJSON(t, s); got != `{"state":"off","domains":[]}` {
			t.Fatalf("vocabulary status = %s, want off", got)
		}
	}
}

func vocabularyStatusJSON(t *testing.T, s *Server) string {
	t.Helper()
	rr := doReq(t, s.StatusHandler(), http.MethodGet, "/v1/agent/status", "", nil)
	var body map[string]json.RawMessage
	if rr.Code != http.StatusOK || json.Unmarshal(rr.Body.Bytes(), &body) != nil {
		t.Fatalf("status = %d: %s", rr.Code, rr.Body.String())
	}
	return string(body["vocabulary"])
}

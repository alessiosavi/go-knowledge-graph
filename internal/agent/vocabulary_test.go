package agent

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/alessiosavi/go-knowledge-graph/internal/config"
	"github.com/alessiosavi/go-knowledge-graph/internal/vocabulary"
)

type startupEvidence struct {
	reads           int
	passageErr      error
	waitForDeadline bool
	deadlineLog     []time.Time
}

func (s *startupEvidence) DomainStores(ctx context.Context, domain string) (bool, []string, error) {
	deadline, _ := ctx.Deadline()
	s.deadlineLog = append(s.deadlineLog, deadline)
	if domain == "fixture-multi" {
		return true, []string{"fixture.invalid", "second.invalid"}, nil
	}
	return true, []string{"fixture.invalid"}, nil
}

func (s *startupEvidence) Passage(ctx context.Context, scope vocabulary.Scope, id string) (vocabulary.Passage, error) {
	s.reads++
	if s.waitForDeadline {
		<-ctx.Done()
		return vocabulary.Passage{}, ctx.Err()
	}
	if s.passageErr != nil {
		return vocabulary.Passage{}, s.passageErr
	}
	if scope != (vocabulary.Scope{Domain: "fixture-primary", Store: "fixture.invalid"}) {
		return vocabulary.Passage{}, vocabulary.ErrPassageNotFound
	}
	text := []byte("sample text")
	return vocabulary.Passage{ID: id, Text: text, SHA256: fmt.Sprintf("%x", sha256.Sum256(text))}, nil
}

func (*startupEvidence) RecordText(context.Context, vocabulary.Scope, string, string) (string, bool, error) {
	return "", false, nil
}

const startupVocabularyFixture = `{
  "domain": %q, "version": 2, "locale": "en", "terms": [{
    "id": "sample-term", "phrases": ["sample term"], "readings": [{
      "id": "sample-reading", "label": "Sample label", "product_query": "sample query",
      "product_type_any": ["sample type"], "require_any": ["sample"],
      "passages": [{"id": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa-c1", "sha256": "%x"}]
    }]
  }]
}
`

func writeStartupVocabulary(t *testing.T, dir, domain string) []byte {
	t.Helper()
	raw := []byte(fmt.Sprintf(startupVocabularyFixture, domain, sha256.Sum256([]byte("sample text"))))
	if err := os.WriteFile(filepath.Join(dir, domain+".json"), raw, 0600); err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestVocabularyStartupStatus(t *testing.T) {
	dir := t.TempDir()
	files := map[string][]byte{
		"fixture-primary": writeStartupVocabulary(t, dir, "fixture-primary"),
		"fixture-multi":   writeStartupVocabulary(t, dir, "fixture-multi"),
		"fixture-bad":     []byte(`{`),
	}
	if err := os.WriteFile(filepath.Join(dir, "fixture-bad.json"), files["fixture-bad"], 0600); err != nil {
		t.Fatal(err)
	}
	ev := &startupEvidence{}
	startup := LoadVocabulary(t.Context(), config.VocabularyConfig{Dir: dir, StartupTimeout: time.Second}, ev, ev)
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
		startup := LoadVocabulary(t.Context(), config.VocabularyConfig{Dir: dir, StartupTimeout: time.Second}, nil, nil)
		s := NewServer(config.Config{}, nil, nil)
		s.SetVocabulary(startup)
		if got := vocabularyStatusJSON(t, s); got != `{"state":"off","domains":[]}` {
			t.Fatalf("vocabulary status = %s, want off", got)
		}
	}
}

func TestVocabularyStartupSharedDeadline(t *testing.T) {
	dir := t.TempDir()
	writeStartupVocabulary(t, dir, "fixture-primary")
	writeStartupVocabulary(t, dir, "fixture-multi")
	const timeout = 2 * time.Second
	ev := &startupEvidence{}
	start := time.Now()
	startup := LoadVocabulary(t.Context(), config.VocabularyConfig{Dir: dir, StartupTimeout: timeout}, ev, ev)
	end := time.Now()
	if len(ev.deadlineLog) != 3 {
		t.Fatalf("startup binding reads = %d, want one for the multi-store domain and two for the single-store domain", len(ev.deadlineLog))
	}
	deadline := ev.deadlineLog[0]
	if !deadline.Equal(ev.deadlineLog[1]) || !deadline.Equal(ev.deadlineLog[2]) ||
		deadline.Before(start.Add(timeout)) || deadline.After(end.Add(timeout)) {
		t.Fatalf("startup evidence deadlines = %v, want one shared %v budget", ev.deadlineLog, timeout)
	}
	if startup.status.State != "on" {
		t.Fatalf("startup state = %s, want on", startup.status.State)
	}
}

func TestVocabularyStartupDeadlineStopsBlockedEvidenceRead(t *testing.T) {
	dir := t.TempDir()
	writeStartupVocabulary(t, dir, "fixture-primary")
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	ev := &startupEvidence{waitForDeadline: true}
	startup := LoadVocabulary(ctx, config.VocabularyConfig{Dir: dir, StartupTimeout: 250 * time.Millisecond}, ev, ev)
	if ev.reads != 1 || ctx.Err() != nil || startup.status.State != "error" ||
		len(startup.status.Domains) != 1 || len(startup.status.Domains[0].Disabled) != 1 ||
		startup.status.Domains[0].Disabled[0].Reason != "evidence_read_error" {
		t.Fatalf("deadline startup = %+v, reads = %d, parent context = %v", startup.status, ev.reads, ctx.Err())
	}
}

type lateStartupEvidence struct {
	startupEvidence
}

func (s *lateStartupEvidence) Passage(ctx context.Context, scope vocabulary.Scope, id string) (vocabulary.Passage, error) {
	passage, err := s.startupEvidence.Passage(ctx, scope, id)
	<-ctx.Done()
	return passage, err
}

func TestVocabularyStartupRejectsResultAfterDeadline(t *testing.T) {
	dir := t.TempDir()
	writeStartupVocabulary(t, dir, "fixture-primary")
	ev := &lateStartupEvidence{}
	startup := LoadVocabulary(t.Context(), config.VocabularyConfig{Dir: dir, StartupTimeout: 250 * time.Millisecond}, ev, ev)
	if ev.reads != 1 || startup.status.State != "error" || len(startup.active) != 0 ||
		len(startup.status.Domains) != 1 || len(startup.status.Domains[0].Disabled) != 1 ||
		startup.status.Domains[0].Disabled[0].Reason != "evidence_read_error" {
		t.Fatalf("successful passage returned after the startup deadline: status=%+v, active=%d, reads=%d", startup.status, len(startup.active), ev.reads)
	}
}

func TestVocabularyStartupReadErrorRequiresRestart(t *testing.T) {
	dir := t.TempDir()
	writeStartupVocabulary(t, dir, "fixture-primary")
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	const privateDetail = "simulated private data"
	ev := &startupEvidence{passageErr: fmt.Errorf("%s: %w", privateDetail, context.DeadlineExceeded)}
	cfg := config.VocabularyConfig{Dir: dir, StartupTimeout: time.Second}
	startup := LoadVocabulary(t.Context(), cfg, ev, ev)
	s := NewServer(config.Config{}, nil, nil)
	s.SetVocabulary(startup)
	ev.passageErr = nil
	if status := vocabularyStatusJSON(t, s); !strings.Contains(status, `"reason":"evidence_read_error"`) || len(startup.active) != 0 || ev.reads != 1 {
		t.Fatalf("vocabulary status after recovery = %s, active = %d, reads = %d", status, len(startup.active), ev.reads)
	}
	if !strings.Contains(logs.String(), "cause=deadline_exceeded") || strings.Contains(logs.String(), privateDetail) {
		t.Fatalf("want sanitized deadline cause, got %s", &logs)
	}
	if restarted := LoadVocabulary(t.Context(), cfg, ev, ev); restarted.status.State != "on" {
		t.Fatalf("startup state after restart = %s, want on", restarted.status.State)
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

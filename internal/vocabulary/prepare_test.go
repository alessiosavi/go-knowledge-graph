package vocabulary

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"testing"
)

func testDigest(text string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(text))) }

type bindingStub struct {
	ids []string
	err error
}

func (b bindingStub) DomainStores(context.Context, string) (bool, []string, error) {
	return true, b.ids, b.err
}

type evidenceStub struct {
	passages   map[string]string
	record     string
	scope      Scope
	passageErr error
	recordErr  error
}

func (e evidenceStub) Passage(_ context.Context, scope Scope, id string) (Passage, error) {
	if e.passageErr != nil {
		return Passage{}, e.passageErr
	}
	text, found := e.passages[id]
	if scope != e.scope || !found {
		return Passage{}, fmt.Errorf("scoped read: %w", ErrPassageNotFound)
	}
	return Passage{ID: id, Text: []byte(text), SHA256: testDigest(text)}, nil
}

func (e evidenceStub) RecordText(_ context.Context, scope Scope, _, _ string) (string, bool, error) {
	return e.record, scope == e.scope, e.recordErr
}

func TestPrepareStoreBinding(t *testing.T) {
	v := validVocabulary()
	for _, tc := range []struct {
		name  string
		store bindingStub
		state string
	}{
		{"multiple_stores", bindingStub{ids: []string{"catalogue.invalid", "another.invalid"}}, "off"},
		{"no_store", bindingStub{}, "off"},
		{"binding_error", bindingStub{err: errors.New("read failed")}, "error"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// A nil checker also asserts that an unavailable binding prevents evidence reads.
			active, status := Prepare(t.Context(), v, "file-digest", tc.store, nil)
			if status.Domain != v.Domain || status.State != tc.state || status.Digest != "file-digest" || len(active.Terms) != 0 {
				t.Fatalf("Prepare = %+v, %+v", active, status)
			}
		})
	}
}

func TestPrepareStalePassageDisablesOnlyWholeTerm(t *testing.T) {
	v := validVocabulary()
	stale := v.Terms[0].Readings[0]
	stale.ID = "reading-stale"
	stale.PickPhrases = []string{"alternate choice"}
	stale.OtherTypePhrases, stale.OtherTypeNote = nil, ""
	stale.Passages = []PassageRef{{ID: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb-c1", SHA256: testDigest("previous text")}}
	v.Terms[0].Readings = append(v.Terms[0].Readings, stale)
	other := validVocabulary().Terms[0]
	other.ID, other.Readings[0].ID = "term-b", "reading-b"
	v.Terms = append(v.Terms, other)
	store := bindingStub{ids: []string{"catalogue.invalid"}}
	ev := evidenceStub{
		passages: map[string]string{other.Readings[0].Passages[0].ID: "source text", stale.Passages[0].ID: "changed text"},
		record:   "sample value", scope: Scope{Domain: v.Domain, Store: store.ids[0]},
	}
	active, status := Prepare(t.Context(), v, testDigest("exact file bytes\n"), store, ev)
	if !reflect.DeepEqual(active.Terms, []Term{other}) || active.Scope != ev.scope || len(v.Terms[0].Readings) != 2 {
		t.Fatalf("active = %+v, original = %+v", active, v)
	}
	got, err := json.Marshal(status)
	if err != nil {
		t.Fatal(err)
	}
	const want = `{"domain":"fixture-domain","state":"on","digest":"ed840010a79cdc3e9ed58b6de0bf2bd64871aa604e958518b24d329765f71b37","disabled":[{"term":"term-a","reason":"stale_passage"}]}`
	if string(got) != want {
		t.Fatalf("status JSON = %s, want %s", got, want)
	}
}

func TestPrepareUnavailableEvidence(t *testing.T) {
	for _, tc := range []struct {
		name, reason string
		mutate       func(*evidenceStub)
	}{
		{"missing_passage", "missing_passage", func(e *evidenceStub) { e.passages = nil }},
		{"outside_scope", "missing_passage", func(e *evidenceStub) { e.scope.Domain = "fixture-outside" }},
		{"record_mismatch", "record_mismatch", func(e *evidenceStub) { e.record = "other value" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := validVocabulary()
			store := bindingStub{ids: []string{"catalogue.invalid"}}
			ev := evidenceStub{
				passages: map[string]string{v.Terms[0].Readings[0].Passages[0].ID: "source text"},
				record:   "sample value", scope: Scope{Domain: v.Domain, Store: store.ids[0]},
			}
			tc.mutate(&ev)
			active, status := Prepare(t.Context(), v, "file-digest", store, ev)
			want := []DisabledTerm{{Term: v.Terms[0].ID, Reason: tc.reason}}
			if len(active.Terms) != 0 || status.State != "off" || !reflect.DeepEqual(status.Disabled, want) {
				t.Fatalf("Prepare = %+v, %+v, want the term disabled for %s", active, status, tc.reason)
			}
		})
	}
}

func TestPrepareEvidenceReadErrors(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*evidenceStub)
	}{
		{"passage_timeout", func(e *evidenceStub) { e.passageErr = context.DeadlineExceeded }},
		{"record_failure", func(e *evidenceStub) { e.recordErr = errors.New("temporary read failure") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := validVocabulary()
			store := bindingStub{ids: []string{"catalogue.invalid"}}
			ev := evidenceStub{
				passages: map[string]string{v.Terms[0].Readings[0].Passages[0].ID: "source text"},
				record:   "sample value", scope: Scope{Domain: v.Domain, Store: store.ids[0]},
			}
			tc.mutate(&ev)
			active, status := Prepare(t.Context(), v, "file-digest", store, ev)
			want := []DisabledTerm{{Term: v.Terms[0].ID, Reason: "evidence_read_error"}}
			if len(active.Terms) != 0 || status.State != "error" || !reflect.DeepEqual(status.Disabled, want) {
				t.Fatalf("Prepare = %+v, %+v, want the term disabled for a read error", active, status)
			}
		})
	}
}

type cancelAfterRecord struct {
	evidenceStub
	cancel context.CancelFunc
}

func (e cancelAfterRecord) RecordText(ctx context.Context, scope Scope, productID, key string) (string, bool, error) {
	text, found, err := e.evidenceStub.RecordText(ctx, scope, productID, key)
	e.cancel()
	return text, found, err
}

func TestPrepareRejectsRecordReadAfterContextCancellation(t *testing.T) {
	v := validVocabulary()
	store := bindingStub{ids: []string{"catalogue.invalid"}}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	ev := cancelAfterRecord{cancel: cancel, evidenceStub: evidenceStub{
		passages: map[string]string{v.Terms[0].Readings[0].Passages[0].ID: "source text"},
		record:   "sample value", scope: Scope{Domain: v.Domain, Store: store.ids[0]},
	}}
	active, status := Prepare(ctx, v, "file-digest", store, ev)
	want := []DisabledTerm{{Term: v.Terms[0].ID, Reason: "evidence_read_error"}}
	if len(active.Terms) != 0 || status.State != "error" || !reflect.DeepEqual(status.Disabled, want) {
		t.Fatalf("Prepare = %+v, %+v, want canceled record read to disable the term", active, status)
	}
}

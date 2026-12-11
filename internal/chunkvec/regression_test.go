package chunkvec

import (
	"fmt"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/alessiosavi/go-knowledge-graph/internal/embed"
	"github.com/alessiosavi/go-knowledge-graph/internal/graph"
)

func TestReviewUniformRequestRejectionDoesNotParkCorpus(t *testing.T) {
	st, batch := workerFixture()
	st.items = nil
	for i := range 32 {
		st.items = append(st.items, graph.ChunkVectorInput{ID: fmt.Sprintf("%02d", i), Text: "Valid text", Fingerprint: "one"})
	}
	batch.forTexts = func([]string) ([]embed.ChunkEntry, error) {
		return nil, embed.HTTPError{Status: http.StatusUnprocessableEntity}
	}
	w := NewWorker(st, batch, nil, nil)
	now := time.Now()
	if err := w.step(t.Context(), now); err != nil {
		t.Fatal(err)
	}
	if batch.calls > 7 || len(st.items) != 32 || slices.ContainsFunc(st.items, func(item graph.ChunkVectorInput) bool { return item.Attempts != 0 }) || st.state.RetryAt.IsZero() {
		t.Fatalf("request-wide 422: provider calls=%d, pending=%d/32, failure writes=%d, backoff=%v", batch.calls, len(st.items), len(st.writes), st.state.RetryAt)
	}
}

func TestReviewTransientBackoffSurvivesPartialCommitFailure(t *testing.T) {
	st, batch := workerFixture()
	st.items = append(st.items, graph.ChunkVectorInput{ID: "d", Text: "Other passage", Fingerprint: "two"})
	batch.forTexts = func([]string) ([]embed.ChunkEntry, error) {
		return []embed.ChunkEntry{{Vector: []float64{1}}, {Transient: true}}, nil
	}
	st.rejectCommits = true
	w := NewWorker(st, batch, nil, nil)
	if err := w.step(t.Context(), time.Now()); err == nil {
		t.Fatal("expected injected commit error")
	}
	if st.state.RetryAt.IsZero() {
		t.Fatal("per-entry outage did not persist backoff when another entry's commit failed")
	}
}

func TestChunkWorkerLocalCooldownWhenBackoffWriteFails(t *testing.T) {
	st, batch := workerFixture()
	st.rejectBackoff = true
	batch.response = func() ([]embed.ChunkEntry, error) {
		return nil, embed.HTTPError{Status: http.StatusTooManyRequests, RetryAfter: time.Minute}
	}
	now := time.Unix(100, 0)
	w := NewWorker(st, batch, nil, nil)
	if err := w.step(t.Context(), now); err == nil || batch.calls != 1 {
		t.Fatalf("backoff write failure: calls=%d, err=%v", batch.calls, err)
	}
	if err := w.step(t.Context(), now.Add(30*time.Second)); err != nil || batch.calls != 1 {
		t.Fatalf("retried ahead of hint: calls=%d, err=%v", batch.calls, err)
	}
	st.rejectBackoff = false
	if err := w.step(t.Context(), now.Add(61*time.Second)); err != nil || batch.calls != 2 || st.state.TransientFailures != 2 {
		t.Fatalf("retry after cooldown: calls=%d, state=%+v, err=%v", batch.calls, st.state, err)
	}
}

func TestChunkWorkerEmptyPollSlowsToAMinute(t *testing.T) {
	st, batch := workerFixture()
	st.items = nil
	st.state.Phase, st.state.IndexedGeneration = graph.ChunkVectorReady, st.state.TargetGeneration
	w := NewWorker(st, batch, nil, nil)
	now := time.Unix(100, 0)
	for tick := range 180 {
		if err := w.step(t.Context(), now.Add(time.Duration(tick)*time.Second)); err != nil {
			t.Fatal(err)
		}
	}
	// Initial poll, then at 1, 3, 7, 15, 31, 63 and 123 seconds.
	if st.polls != 8 || w.idleDelay != time.Minute || batch.calls != 0 {
		t.Fatalf("polls=%d idle=%v calls=%d", st.polls, w.idleDelay, batch.calls)
	}
}

func TestChunkWorkerUsesAdapterInputCount(t *testing.T) {
	st, batch := workerFixture()
	st.items = append(st.items, graph.ChunkVectorInput{ID: "d", Text: st.items[0].Text, Fingerprint: "two"})
	batch.inputLimit = 1
	w := NewWorker(st, batch, nil, nil)
	now := time.Unix(100, 0)
	for tick := range 2 {
		if err := w.step(t.Context(), now.Add(time.Duration(tick)*time.Second)); err != nil {
			t.Fatal(err)
		}
	}
	if len(st.items) != 0 || batch.calls != 2 || w.cursor != "d" {
		t.Fatalf("pending=%v calls=%d cursor=%q", st.items, batch.calls, w.cursor)
	}
}

func TestChunkWorkerMoveOutDuringRequest(t *testing.T) {
	st, batch := workerFixture()
	w := NewWorker(st, batch, nil, nil)
	batch.response = func() ([]embed.ChunkEntry, error) {
		st.items = nil
		return []embed.ChunkEntry{{Vector: []float64{1}}}, nil
	}
	if err := w.step(t.Context(), time.Now()); err != nil || batch.calls != 1 || len(st.writes) != 0 {
		t.Fatalf("retired input: calls=%d writes=%v err=%v", batch.calls, st.writes, err)
	}
}

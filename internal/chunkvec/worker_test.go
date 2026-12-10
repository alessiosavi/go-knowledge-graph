package chunkvec

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/alessiosavi/go-knowledge-graph/internal/embed"
	"github.com/alessiosavi/go-knowledge-graph/internal/graph"
)

type memoryChunkStore struct {
	state          graph.ChunkVectorState
	items          []graph.ChunkVectorInput
	beforeDispatch func()
	writes         []graph.ChunkVectorResult
	rejectCommits  bool
}

func (*memoryChunkStore) EnsureChunkVectorIndex(context.Context) error     { return nil }
func (*memoryChunkStore) AdmitChunkVectorBatch(context.Context, int) error { return nil }

func (s *memoryChunkStore) ChunkVectorState(context.Context) (graph.ChunkVectorState, error) {
	return s.state, nil
}
func (*memoryChunkStore) ChunkVectorIngestBusy(context.Context) (bool, error) { return false, nil }
func (s *memoryChunkStore) PendingChunkVectors(context.Context, string, string, int) ([]graph.ChunkVectorInput, error) {
	return s.items, nil
}
func (s *memoryChunkStore) DispatchChunkVectors(_ context.Context, _ string, _ []graph.ChunkVectorInput) ([]graph.ChunkVectorInput, error) {
	if s.beforeDispatch != nil {
		s.beforeDispatch()
	}
	return s.items, nil
}
func (s *memoryChunkStore) CommitChunkVectors(_ context.Context, _ string, results []graph.ChunkVectorResult) (int, error) {
	if s.rejectCommits {
		return 0, errors.New("process stopped before commit")
	}
	s.writes = append(s.writes, results...)
	for _, r := range results {
		if r.PermanentFailure {
			s.items[0].Attempts++
			if s.items[0].Attempts < graph.ChunkVectorMaxAttempts {
				continue
			}
		}
		s.items = nil
	}
	return len(results), nil
}
func (s *memoryChunkStore) RecordChunkVectorBackoff(_ context.Context, _ string, until time.Time, failures int) error {
	s.state.RetryAt, s.state.TransientFailures = until, failures
	return nil
}
func (s *memoryChunkStore) ClearChunkVectorBatch(context.Context, string, int) (bool, error) {
	return true, nil
}
func (s *memoryChunkStore) ChunkVectorStats(context.Context, string) (graph.ChunkVectorStats, error) {
	remaining := len(s.items)
	return graph.ChunkVectorStats{Eligible: 1, Embedded: 1 - remaining, Pending: remaining}, nil
}
func (s *memoryChunkStore) AdvanceChunkVectorPhase(_ context.Context, _ string, old, next graph.ChunkVectorPhase) error {
	if s.state.Phase != old {
		return errors.New("phase changed")
	}
	s.state.Phase = next
	if next == graph.ChunkVectorReady {
		s.state.IndexedGeneration = s.state.TargetGeneration
	}
	return nil
}

type batchFunc struct {
	calls    int
	response func() ([]embed.ChunkEntry, error)
}

func (*batchFunc) ChunkBatchLimits() embed.ChunkBatchLimits {
	return embed.ChunkBatchLimits{Inputs: 32, InputBytes: 8000, RequestBytes: 32000}
}
func (f *batchFunc) EmbedChunkBatch(ctx context.Context, texts []string) ([]embed.ChunkEntry, error) {
	f.calls++
	if len(texts) != 1 || texts[0] != "Title\nPassage" {
		return nil, errors.New("unexpected inputs")
	}
	return f.response()
}

func workerFixture() (*memoryChunkStore, *batchFunc) {
	return &memoryChunkStore{
		state: graph.ChunkVectorState{Phase: graph.ChunkVectorBackfilling, TargetGeneration: "one"},
		items: []graph.ChunkVectorInput{{ID: "c", Text: "Title\nPassage", Fingerprint: "one"}},
	}, &batchFunc{response: func() ([]embed.ChunkEntry, error) {
		return []embed.ChunkEntry{{Vector: []float64{1}}}, nil
	}}
}

func TestChunkWorkerTransientRecoveryAndCrashReplay(t *testing.T) {
	st, batch := workerFixture()
	now := time.Unix(100, 0)
	goodResponse := batch.response
	batch.response = func() ([]embed.ChunkEntry, error) { return []embed.ChunkEntry{{Transient: true}}, nil }
	w := Worker{store: st, batch: batch}
	if err := w.step(t.Context(), now); err != nil {
		t.Fatal(err)
	}
	if len(st.writes) != 0 || !st.state.RetryAt.After(now) {
		t.Fatalf("transient state: %+v", st)
	}
	w = Worker{store: st, batch: batch}
	if err := w.step(t.Context(), now); err != nil || batch.calls != 1 {
		t.Fatalf("restart dispatched during backoff: calls=%d, %v", batch.calls, err)
	}

	now = st.state.RetryAt
	batch.response = goodResponse
	st.rejectCommits = true
	if err := w.step(t.Context(), now); err == nil || len(st.items) != 1 {
		t.Fatalf("failed commit should leave pending: %v", err)
	}
	st.rejectCommits = false
	w = Worker{store: st, batch: batch}
	if err := w.step(t.Context(), now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if len(st.writes) != 1 || len(st.items) != 0 || batch.calls != 3 {
		t.Fatalf("replay calls=%d, store=%+v", batch.calls, st)
	}
}

func TestChunkWorkerParksPermanentFailures(t *testing.T) {
	st, batch := workerFixture()
	batch.response = func() ([]embed.ChunkEntry, error) { return []embed.ChunkEntry{{Permanent: true}}, nil }
	w := Worker{store: st, batch: batch}
	for attempt := range graph.ChunkVectorMaxAttempts {
		if err := w.step(t.Context(), time.Unix(int64(attempt+1), 0)); err != nil {
			t.Fatal(err)
		}
	}
	if len(st.items) != 0 || len(st.writes) != graph.ChunkVectorMaxAttempts || !st.state.RetryAt.IsZero() {
		t.Fatalf("permanent failure state: %+v", st)
	}
}

func TestChunkWorkerMoveOutBeforeDispatch(t *testing.T) {
	st, batch := workerFixture()
	st.beforeDispatch = func() { st.items = nil }
	w := Worker{store: st, batch: batch}
	if err := w.step(t.Context(), time.Now()); err != nil {
		t.Fatal(err)
	}
	if batch.calls != 0 || len(st.writes) != 0 {
		t.Fatalf("revoked chunk was sent, calls=%d", batch.calls)
	}
}

func TestChunkWorkerResumesEachPersistedPhase(t *testing.T) {
	for _, tc := range []struct{ phase, want graph.ChunkVectorPhase }{
		{graph.ChunkVectorClearing, graph.ChunkVectorBackfilling},
		{graph.ChunkVectorBackfilling, graph.ChunkVectorValidating},
		{graph.ChunkVectorValidating, graph.ChunkVectorReady},
		{graph.ChunkVectorReady, graph.ChunkVectorReady},
	} {
		t.Run(string(tc.phase), func(t *testing.T) {
			st, batch := workerFixture()
			st.state.Phase, st.items = tc.phase, nil
			w := Worker{store: st, batch: batch}
			if err := w.step(t.Context(), time.Now()); err != nil {
				t.Fatal(err)
			}
			if st.state.Phase != tc.want || batch.calls != 0 {
				t.Fatalf("phase=%s calls=%d", st.state.Phase, batch.calls)
			}
		})
	}
}

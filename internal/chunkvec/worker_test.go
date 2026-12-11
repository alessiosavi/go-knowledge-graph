package chunkvec

import (
	"context"
	"errors"
	"slices"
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
	busy           bool
	rejectBackoff  bool
	polls          int
}

func (*memoryChunkStore) EnsureChunkVectorIndex(context.Context) error     { return nil }
func (*memoryChunkStore) AdmitChunkVectorBatch(context.Context, int) error { return nil }

func (s *memoryChunkStore) ChunkVectorState(context.Context) (graph.ChunkVectorState, error) {
	return s.state, nil
}
func (s *memoryChunkStore) PendingChunkVectors(_ context.Context, _, after string, limit int) ([]graph.ChunkVectorInput, error) {
	s.polls++
	out := make([]graph.ChunkVectorInput, 0, limit)
	for _, item := range s.items {
		if item.ID > after && len(out) < limit {
			out = append(out, item)
		}
	}
	return out, nil
}
func (s *memoryChunkStore) ApprovedChunkVectorInputs(_ context.Context, _ string, claims []graph.ChunkVectorInput) ([]graph.ChunkVectorInput, error) {
	if s.beforeDispatch != nil {
		s.beforeDispatch()
	}
	var approved []graph.ChunkVectorInput
	for _, claim := range claims {
		for _, item := range s.items {
			if claim.ID == item.ID && claim.Fingerprint == item.Fingerprint {
				approved = append(approved, item)
			}
		}
	}
	return approved, nil
}
func (s *memoryChunkStore) CommitChunkVectors(_ context.Context, _ string, results []graph.ChunkVectorResult) (int, error) {
	if s.rejectCommits {
		return 0, errors.New("process stopped before commit")
	}
	count := 0
	for _, r := range results {
		i := slices.IndexFunc(s.items, func(item graph.ChunkVectorInput) bool {
			return item.ID == r.ID && item.Fingerprint == r.Fingerprint
		})
		if i == -1 {
			continue
		}
		count++
		s.writes = append(s.writes, r)
		if r.PermanentFailure {
			s.items[i].Attempts++
			if s.items[i].Attempts < graph.ChunkVectorMaxAttempts {
				continue
			}
		}
		s.items = slices.Delete(s.items, i, i+1)
	}
	return count, nil
}
func (s *memoryChunkStore) RecordChunkVectorBackoff(ctx context.Context, _ string, until time.Time, failures int) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.rejectBackoff {
		return errors.New("backoff write failed")
	}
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
	calls      int
	inputLimit int
	response   func() ([]embed.ChunkEntry, error)
	forTexts   func([]string) ([]embed.ChunkEntry, error)
}

func (f *batchFunc) ChunkBatchLimits() embed.ChunkBatchLimits {
	return embed.ChunkBatchLimits{Inputs: f.inputLimit, InputBytes: embed.ChunkInputBytes, RequestBytes: 32000}
}
func (f *batchFunc) EmbedChunkBatch(_ context.Context, texts []string) ([]embed.ChunkEntry, error) {
	f.calls++
	if f.forTexts != nil {
		return f.forTexts(texts)
	}
	if len(texts) != 1 || texts[0] != "Title\nPassage" {
		return nil, errors.New("unexpected inputs")
	}
	return f.response()
}

func workerFixture() (*memoryChunkStore, *batchFunc) {
	return &memoryChunkStore{
		state: graph.ChunkVectorState{Phase: graph.ChunkVectorBackfilling, TargetGeneration: "one"},
		items: []graph.ChunkVectorInput{{ID: "c", Text: "Title\nPassage", Fingerprint: "one"}},
	}, &batchFunc{inputLimit: 32, response: func() ([]embed.ChunkEntry, error) {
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
	for attempt := range 2 * graph.ChunkVectorMaxAttempts {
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
	if batch.calls != 0 || len(st.writes) != 0 || w.cursor != "" {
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

func TestChunkWorkerProgressDuringSustainedIngest(t *testing.T) {
	st, batch := workerFixture()
	st.busy = true
	st.items = append(st.items, graph.ChunkVectorInput{ID: "d", Text: st.items[0].Text, Fingerprint: "two"})
	w := NewWorker(st, batch, nil, func() bool { return st.busy })
	now := time.Now()
	for tick := range 6 {
		if err := w.step(t.Context(), now.Add(time.Duration(tick)*time.Second)); err != nil {
			t.Fatal(err)
		}
		want := 1
		if tick == 5 {
			want = 2
		}
		if batch.calls != want {
			t.Fatalf("tick %d: calls=%d, want %d", tick, batch.calls, want)
		}
	}
	if len(st.items) != 0 {
		t.Fatalf("approved inputs remain during sustained unrelated ingest: %v", st.items)
	}
}

func TestChunkWorkerTitleChangeDuringRequest(t *testing.T) {
	st, batch := workerFixture()
	w := NewWorker(st, batch, nil, func() bool { return st.busy })
	batch.response = func() ([]embed.ChunkEntry, error) {
		// A title repair commits during the embedding request.
		st.items[0].Text, st.items[0].Fingerprint = "New title\nPassage", "repaired"
		return []embed.ChunkEntry{{Vector: []float64{1}}}, nil
	}
	if err := w.step(t.Context(), time.Now()); err != nil || len(st.writes) != 0 || len(st.items) != 1 {
		t.Fatalf("in-flight old-title vector should be discarded: writes=%v, pending=%v, err=%v", st.writes, st.items, err)
	}
}

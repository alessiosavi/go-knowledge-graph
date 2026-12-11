package chunkvec

import (
	"net/http"
	"testing"
	"time"

	"github.com/alessiosavi/go-knowledge-graph/internal/embed"
	"github.com/alessiosavi/go-knowledge-graph/internal/graph"
)

func TestSingletonRejectedBatchParks(t *testing.T) {
	st, batch := workerFixture()
	batch.response = func() ([]embed.ChunkEntry, error) {
		return nil, embed.HTTPError{Status: http.StatusUnprocessableEntity}
	}
	w := Worker{store: st, batch: batch}
	now := time.Unix(100, 0)
	for n := 1; n <= graph.ChunkVectorMaxAttempts; n++ {
		if err := w.step(t.Context(), now); err != nil {
			t.Fatal(err)
		}
		if batch.calls != n || st.state.RetryAt.IsZero() {
			t.Fatalf("step %d: calls=%d, backoff=%v", n, batch.calls, st.state.RetryAt)
		}
		if err := w.step(t.Context(), now.Add(time.Second)); err != nil || batch.calls != n {
			t.Fatalf("called during backoff: calls=%d, err=%v", batch.calls, err)
		}
		now = st.state.RetryAt
	}
	if len(st.items) != 0 {
		t.Fatalf("singleton was rejected %d times and is still pending with %d attempts", batch.calls, st.items[0].Attempts)
	}
}

func TestChunkWorkerSplitsRejectedBatchAndPreservesOutageBackoff(t *testing.T) {
	for _, status := range []int{400, 413, 422, 401, 403, 429, 503, 0} {
		st, batch := workerFixture()
		st.items = append(st.items, graph.ChunkVectorInput{ID: "d", Text: "Rejected", Fingerprint: "two"})
		batch.forTexts = func(texts []string) ([]embed.ChunkEntry, error) {
			if len(texts) == 1 && texts[0] == "Title\nPassage" {
				return []embed.ChunkEntry{{Vector: []float64{1}}}, nil
			}
			if status == 0 {
				return nil, embed.ErrTransport
			}
			return nil, embed.HTTPError{Status: status}
		}
		w := NewWorker(st, batch, nil, nil)
		if err := w.step(t.Context(), time.Now()); err != nil {
			t.Fatal(err)
		}
		switch status {
		case 400, 413, 422:
			if batch.calls != 3 || len(st.items) != 1 || st.items[0].ID != "d" || st.items[0].Attempts != 1 || st.state.RetryAt.IsZero() {
				t.Fatalf("HTTP %d: calls=%d, items=%v, state=%+v", status, batch.calls, st.items, st.state)
			}
		default:
			if batch.calls != 1 || len(st.writes) != 0 || st.state.RetryAt.IsZero() {
				t.Fatalf("HTTP %d: calls=%d, writes=%v, state=%+v", status, batch.calls, st.writes, st.state)
			}
		}
	}
}

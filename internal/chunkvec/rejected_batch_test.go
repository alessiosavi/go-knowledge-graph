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
	for n := range 2 * graph.ChunkVectorMaxAttempts {
		if err := w.step(t.Context(), time.Unix(int64(n+1)*3600, 0)); err != nil {
			t.Fatal(err)
		}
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
		w := NewWorker(st, batch, nil)
		if err := w.step(t.Context(), time.Now()); err != nil {
			t.Fatal(err)
		}
		switch status {
		case 400, 413, 422:
			if batch.calls != 3 || len(st.items) != 1 || st.items[0].ID != "d" || st.items[0].Attempts != 1 || !st.state.RetryAt.IsZero() {
				t.Fatalf("HTTP %d: calls=%d, items=%v, state=%+v", status, batch.calls, st.items, st.state)
			}
		default:
			if batch.calls != 1 || len(st.writes) != 0 || st.state.RetryAt.IsZero() {
				t.Fatalf("HTTP %d: calls=%d, writes=%v, state=%+v", status, batch.calls, st.writes, st.state)
			}
		}
	}
}

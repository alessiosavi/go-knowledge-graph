package chunkvec

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"github.com/alessiosavi/go-knowledge-graph/internal/embed"
	"github.com/alessiosavi/go-knowledge-graph/internal/graph"
)

func TestR3SplitBudgetMakesNoProgressOnRecoverable413(t *testing.T) {
	st, batch := workerFixture()
	st.items = nil
	for i := range 32 {
		st.items = append(st.items, graph.ChunkVectorInput{
			ID: fmt.Sprintf("%02d", i), Text: "Valid text", Fingerprint: "one",
		})
	}
	var requestSizes []int
	batch.forTexts = func(texts []string) ([]embed.ChunkEntry, error) {
		requestSizes = append(requestSizes, len(texts))
		if len(texts) > 4 {
			return nil, embed.HTTPError{Status: http.StatusRequestEntityTooLarge}
		}
		results := make([]embed.ChunkEntry, len(texts))
		for i := range results {
			results[i].Vector = []float64{1}
		}
		return results, nil
	}
	w := NewWorker(st, batch, nil, nil)
	synctest.Test(t, func(t *testing.T) {
		for i := 0; i < 10 && len(st.items) != 0; i++ {
			before := batch.calls
			if err := w.step(t.Context(), time.Now()); err != nil {
				t.Fatal(err)
			}
			if batch.calls-before == 0 || batch.calls-before > 7 {
				t.Fatalf("step %d made %d calls, want 1–7", i, batch.calls-before)
			}
			if i > 0 && requestSizes[before] > 4 {
				t.Fatalf("step %d forgot the working batch size: %v", i, requestSizes)
			}
			time.Sleep(max(time.Millisecond, time.Until(st.state.RetryAt)))
		}
		if len(st.items) != 0 || len(st.writes) != 32 {
			t.Fatalf("pending=%d writes=%d request sizes=%v", len(st.items), len(st.writes), requestSizes)
		}
	})
}

func TestR3WorkingBatchDoublesAfterTenSuccessfulSteps(t *testing.T) {
	for _, status := range []int{http.StatusBadRequest, http.StatusRequestEntityTooLarge, http.StatusUnprocessableEntity} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			st, batch := workerFixture()
			st.items = nil
			batch.inputLimit = 8
			for i := range 64 {
				st.items = append(st.items, graph.ChunkVectorInput{ID: fmt.Sprintf("%02d", i), Text: "Valid text", Fingerprint: "one"})
			}
			var sizes []int
			batch.forTexts = func(texts []string) ([]embed.ChunkEntry, error) {
				sizes = append(sizes, len(texts))
				if len(sizes) == 1 {
					return nil, embed.HTTPError{Status: status}
				}
				results := make([]embed.ChunkEntry, len(texts))
				for i := range results {
					results[i].Vector = []float64{1}
				}
				return results, nil
			}
			w := NewWorker(st, batch, nil, nil)
			for i := range 12 {
				start := len(sizes)
				if err := w.step(t.Context(), time.Now()); err != nil {
					t.Fatal(err)
				}
				want := 4
				if i == 0 || i == 11 {
					want = 8
				}
				if len(sizes) == start || sizes[start] != want {
					t.Fatalf("step %d sent sizes %v, want first request of %d", i, sizes[start:], want)
				}
			}
		})
	}
}

type r3SlowAdmissionStore struct {
	*memoryChunkStore
}

func (r3SlowAdmissionStore) AdmitChunkVectorBatch(context.Context, int) error {
	time.Sleep(6 * time.Second)
	return nil
}

type r3ContextBatch struct {
	*batchFunc
	send func(context.Context) ([]embed.ChunkEntry, error)
}

func (b r3ContextBatch) EmbedChunkBatch(ctx context.Context, _ []string) ([]embed.ChunkEntry, error) {
	return b.send(ctx)
}

func TestR3RetryAfterStartsWhenProviderResponds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		st, batch := workerFixture()
		var respondedAt time.Time
		const hint = time.Minute
		provider := r3ContextBatch{batch, func(context.Context) ([]embed.ChunkEntry, error) {
			respondedAt = time.Now()
			return nil, embed.HTTPError{Status: http.StatusTooManyRequests, RetryAfter: hint}
		}}
		w := NewWorker(r3SlowAdmissionStore{st}, provider, nil, nil)
		if err := w.step(t.Context(), time.Now()); err != nil {
			t.Fatal(err)
		}
		if remaining := st.state.RetryAt.Sub(respondedAt); remaining < hint {
			t.Fatalf("Retry-After=%s but durable cooldown after response=%s", hint, remaining)
		}
	})
}

func TestR3StepTimeoutDropsCooldown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		st, batch := workerFixture()
		provider := r3ContextBatch{batch, func(ctx context.Context) ([]embed.ChunkEntry, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		}}
		w := NewWorker(r3SlowAdmissionStore{st}, provider, nil, nil)
		if err := w.step(t.Context(), time.Now()); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("want expired step, got %v", err)
		}
		if !w.retryAt.After(time.Now()) {
			t.Fatalf("step timeout skipped both local and durable cooldown: local=%v durable=%v", w.retryAt, st.state.RetryAt)
		}
		if !st.state.RetryAt.Equal(w.retryAt) {
			t.Fatalf("durable cooldown = %v, want %v", st.state.RetryAt, w.retryAt)
		}
	})
}

func TestR3PartialResultsHonorRetryAfterFromResponse(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		st, batch := workerFixture()
		st.items = append(st.items, graph.ChunkVectorInput{ID: "d", Text: "Other", Fingerprint: "two"})
		var respondedAt time.Time
		provider := r3ContextBatch{batch, func(context.Context) ([]embed.ChunkEntry, error) {
			respondedAt = time.Now()
			time.Sleep(6 * time.Second) // Response headers precede the parsed entries.
			return []embed.ChunkEntry{{Vector: []float64{1}}, {Transient: true}}, embed.HTTPError{
				Status: http.StatusUnprocessableEntity, RetryAfter: time.Minute, ReceivedAt: respondedAt,
			}
		}}
		w := NewWorker(st, provider, nil, nil)
		if err := w.step(t.Context(), time.Now()); err != nil {
			t.Fatal(err)
		}
		if len(st.writes) != 1 || len(st.items) != 1 || st.items[0].ID != "d" || !st.state.RetryAt.Equal(respondedAt.Add(time.Minute)) {
			t.Fatalf("partial progress: writes=%v, pending=%v, cooldown from response=%v", st.writes, st.items, st.state.RetryAt.Sub(respondedAt))
		}
	})
}

type r3DifferentByteCeilings struct {
	*batchFunc
}

func (r3DifferentByteCeilings) ChunkBatchLimits() embed.ChunkBatchLimits {
	return embed.ChunkBatchLimits{Inputs: 4, InputBytes: 2 * embed.ChunkInputBytes, RequestBytes: embed.ChunkInputBytes}
}

func TestR3PrefixFitsBothAdapterByteCeilings(t *testing.T) {
	st, batch := workerFixture()
	w := NewWorker(st, r3DifferentByteCeilings{batch}, nil, nil)
	if err := w.step(t.Context(), time.Now()); err != nil || len(st.items) != 0 {
		t.Fatalf("the prefix fits both advertised byte ceilings: pending=%d err=%v", len(st.items), err)
	}
}

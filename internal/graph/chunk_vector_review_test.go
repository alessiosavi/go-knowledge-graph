package graph

import (
	"context"
	"errors"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/neo4j/neo4j-go-driver/v6/neo4j"

	"github.com/alessiosavi/go-knowledge-graph/internal/config"
)

type r3ApprovalDriver struct {
	neo4j.Driver
	session neo4j.Session
}

type chunkVectorReadSession struct {
	neo4j.Session
	read func(string) []*neo4j.Record
}

func (s chunkVectorReadSession) Run(_ context.Context, query string, _ map[string]any, _ ...func(*neo4j.TransactionConfig)) (neo4j.Result, error) {
	return chunkPageResult{records: s.read(query)}, nil
}

func (chunkVectorReadSession) Close(context.Context) error { return nil }

func (chunkVectorReadSession) ExecuteWrite(_ context.Context, work neo4j.ManagedTransactionWork, _ ...func(*neo4j.TransactionConfig)) (any, error) {
	return work(chunkVectorTestTx{})
}

type chunkVectorTestTx struct{ neo4j.ManagedTransaction }

func (chunkVectorTestTx) Run(_ context.Context, query string, _ map[string]any) (neo4j.Result, error) {
	switch {
	case strings.Contains(query, "RETURN d.status AS status"):
		return chunkVectorTestResult{chunkPageResult{records: []*neo4j.Record{
			{Keys: []string{"status"}, Values: []any{string(StatusDone)}},
		}}}, nil
	case query == chunkStatsQuery:
		return chunkVectorTestResult{chunkPageResult{records: []*neo4j.Record{
			{Keys: []string{"eligible", "embedded"}, Values: []any{int64(1), int64(1)}},
		}}}, nil
	default:
		return chunkVectorTestResult{}, nil
	}
}

type chunkVectorTestResult struct{ chunkPageResult }

func (chunkVectorTestResult) Consume(context.Context) (neo4j.ResultSummary, error) { return nil, nil }

func TestR3ApprovalRetriesAfterDocumentMutation(t *testing.T) {
	for _, mutations := range []int{1, 2} {
		title, body := "Title", "Passage"
		input, fingerprint := chunkVectorInput(title, body, "space")
		reads := 0
		st := &Store{chunkVectors: chunkVectorRuntime{write: true, generation: "one", space: "space"}}
		st.driver = r3ApprovalDriver{session: chunkVectorReadSession{read: func(string) []*neo4j.Record {
			reads++
			if reads <= mutations {
				if !st.mu.TryLock() {
					t.Fatal("approval read held the mutation lock")
				}
				st.mu.Unlock()
				if err := st.DeleteDocument(t.Context(), "some-doc"); err != nil {
					t.Fatal(err)
				}
			}
			return []*neo4j.Record{{Keys: []string{"id", "title", "text"}, Values: []any{"chunk", title, body}}}
		}}}
		got, err := st.ApprovedChunkVectorInputs(t.Context(), "one", []ChunkVectorInput{{ID: "chunk", Text: input, Fingerprint: fingerprint}})
		if err != nil || reads != 2 || len(got) != 2-mutations {
			t.Fatalf("mutations=%d reads=%d approved=%v err=%v", mutations, reads, got, err)
		}
	}
}

func TestR3ChunkDenseReadinessCache(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		reads := 0
		st := &Store{chunkVectors: chunkVectorRuntime{
			cfg:  config.ChunkVectorConfig{Domains: []string{"approved"}},
			read: true, write: true, generation: "one", space: "space",
		}}
		st.driver = r3ApprovalDriver{session: chunkVectorReadSession{read: func(string) []*neo4j.Record {
			reads++
			if reads == 1 || reads == 4 {
				return nil
			}
			return []*neo4j.Record{{Keys: []string{"id"}, Values: []any{"chunk"}}}
		}}}
		check := func(scope Scope, window DateWindow, wantEligible bool, wantReads int) {
			t.Helper()
			got, err := st.ChunkDenseEligible(t.Context(), nil, "space", scope, window)
			if err != nil || got != wantEligible || reads != wantReads {
				t.Fatalf("eligible=%v, reads=%d, err=%v, want eligible=%v, reads=%d", got, reads, err, wantEligible, wantReads)
			}
		}
		scope := Exact("approved")
		check(scope, DateWindow{}, false, 1)
		check(scope, DateWindow{}, false, 1)
		check(Scope{}, DateWindow{}, true, 2)
		window, err := ParseDateWindow("2026-01-01", "")
		if err != nil {
			t.Fatal(err)
		}
		check(scope, window, true, 3)
		if err := st.AdvanceChunkVectorPhase(t.Context(), "one", ChunkVectorValidating, ChunkVectorReady); err != nil {
			t.Fatal(err)
		}
		check(scope, DateWindow{}, false, 4)
		time.Sleep(30 * time.Second)
		check(scope, DateWindow{}, true, 5)
	})
}

func (d r3ApprovalDriver) NewSession(context.Context, neo4j.SessionConfig) neo4j.Session {
	return d.session
}

type r3SlowApprovalSession struct {
	neo4j.Session
	entered chan struct{}
}

func (s r3SlowApprovalSession) Run(ctx context.Context, _ string, _ map[string]any, _ ...func(*neo4j.TransactionConfig)) (neo4j.Result, error) {
	close(s.entered)
	<-ctx.Done()
	return nil, ctx.Err()
}

func (r3SlowApprovalSession) Close(context.Context) error { return nil }

func TestR3StalledApprovalHoldsMutationLock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		entered := make(chan struct{})
		st := &Store{
			driver:       r3ApprovalDriver{session: r3SlowApprovalSession{entered: entered}},
			chunkVectors: chunkVectorRuntime{write: true, generation: "one"},
		}
		done := make(chan error, 1)
		started := time.Now()
		go func() {
			_, err := st.ApprovedChunkVectorInputs(t.Context(), "one", []ChunkVectorInput{{ID: "test"}})
			done <- err
		}()
		<-entered
		time.Sleep(349 * time.Millisecond)
		blocked := !st.mu.TryLock()
		if !blocked {
			st.mu.Unlock()
		}
		if err := <-done; !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("want approval timeout, got %v", err)
		}
		if blocked {
			t.Fatalf("unrelated mutations share an unavailable lock at 349 ms, before the simulated read returned at %s", time.Since(started))
		}
	})
}

package ingest

import (
	"context"
	"testing"
	"testing/synctest"

	"github.com/alessiosavi/go-knowledge-graph/internal/config"
	"github.com/alessiosavi/go-knowledge-graph/internal/graph"
)

type blockedDocumentStore struct {
	*graph.Store
	entered chan struct{}
	release chan struct{}
}

func (s blockedDocumentStore) Document(ctx context.Context, id string) (*graph.Document, error) {
	close(s.entered)
	select {
	case <-s.release:
		return &graph.Document{ID: id, Status: graph.StatusDone}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func TestPipelineBusyThroughLastDocumentProcessing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		store := blockedDocumentStore{entered: make(chan struct{}), release: make(chan struct{})}
		pipe := NewPipeline(config.Config{}, nil, nil, nil, nil)
		pipe.store = store
		busy := pipe.HasQueuedDocuments
		pipe.jobs <- "last"
		if !busy() {
			t.Fatal("queued document was not visible")
		}
		(&Worker{Pipeline: pipe}).Start(ctx)
		<-store.entered
		if len(pipe.jobs) != 0 || !busy() {
			t.Fatal("last document stopped counting as busy when dequeued")
		}
		close(store.release)
		synctest.Wait()
		if busy() {
			t.Fatal("pipeline stayed busy after processing completed")
		}
	})
}

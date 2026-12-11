package graph

import (
	"context"
	"errors"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/alessiosavi/go-knowledge-graph/internal/config"
	"github.com/alessiosavi/go-knowledge-graph/internal/embed"
	"github.com/neo4j/neo4j-go-driver/v6/neo4j"
)

func TestChunkApprovalReleasesMutationLockBeforeDial(t *testing.T) {
	const space, generation = "simulated|fixture|8", "one"
	session := &chunkPageSession{records: []*neo4j.Record{
		{Keys: []string{"id", "title", "text"}, Values: []any{"chunk", "Title", "Passage"}},
	}}
	st := &Store{
		driver:       chunkPageDriver{session: session},
		chunkVectors: chunkVectorRuntime{write: true, space: space, generation: generation},
	}
	entered, release := make(chan struct{}), make(chan struct{})
	defer close(release)
	f := embed.NewFurlsWithProductTransport(config.Config{Embedder: config.EmbedderConfig{
		ProductFURL: "http://fixture.invalid",
	}}, &http.Transport{DialContext: func(context.Context, string, string) (net.Conn, error) {
		close(entered)
		<-release
		return nil, errors.New("fixture stalled dialing")
	}})
	_, fingerprint := chunkVectorInput("Title", "Passage", space)
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		items, err := st.ApprovedChunkVectorInputs(ctx, generation, []ChunkVectorInput{{ID: "chunk", Fingerprint: fingerprint}})
		if err == nil && len(items) == 1 {
			_, err = f.EmbedChunkBatch(ctx, []string{items[0].Text})
		}
		done <- err
	}()
	select {
	case <-entered:
	case err := <-done:
		t.Fatalf("dispatch did not enter the dialer: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	// Both an unrelated upsert and a move of the claimed document enter
	// through this lock. It must be immediately available during the dial.
	if !st.mu.TryLock() {
		t.Fatal("document mutations are blocked by the dial")
	}
	st.mu.Unlock()
}

func TestChunkPrefixV1Fingerprint(t *testing.T) {
	text, fingerprint := chunkVectorInput("Title", "Passage", "simulated|fixture|8")
	const want = "634c5b7cc7073f528f6edf8360105ddc297dc85a3a1f751e526e901ce4ed2c57"
	if text != "Title\nPassage" || fingerprint != want {
		t.Fatalf("prefix-v1 = %q, %q", text, fingerprint)
	}
}

func TestChunkVectorsOffStartupDoesNotAccessStore(t *testing.T) {
	st := &Store{} // Any read or write would need a driver.
	cfg := config.ChunkVectorConfig{Mode: config.ChunkVectorsOff, Domains: []string{"approved"}}
	if err := st.PrepareChunkVectors(t.Context(), cfg, "simulated|fixture|8", 8, true, false, nil, nil); err != nil {
		t.Fatal(err)
	}
	if st.chunkVectors.write || st.chunkVectors.read {
		t.Fatal("off startup enabled a chunk vector leg")
	}
}

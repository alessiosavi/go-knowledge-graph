package main

import (
	"testing"

	"github.com/alessiosavi/go-knowledge-graph/internal/config"
	"github.com/alessiosavi/go-knowledge-graph/internal/graph"
)

func TestPrepareChunkVectorsOffStartsNoWorker(t *testing.T) {
	cfg := config.Config{ChunkVectors: config.ChunkVectorConfig{
		Mode: config.ChunkVectorsOff, Domains: []string{"approved"},
	}}
	worker, err := prepareChunkVectors(t.Context(), &graph.Store{}, cfg, nil, func() bool {
		t.Fatal("off startup probed the ingest queue")
		return false
	}, false, nil)
	if err != nil || worker != nil {
		t.Fatalf("off startup: worker=%v, err=%v", worker, err)
	}
}

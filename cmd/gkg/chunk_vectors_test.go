package main

import (
	"bytes"
	"net"
	"strings"
	"testing"

	"github.com/alessiosavi/go-knowledge-graph/internal/config"
	"github.com/alessiosavi/go-knowledge-graph/internal/graph"
)

func TestServeRejectsOccupiedRESTAddressBeforeOpeningStore(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	t.Setenv("GKG_CONFIG", "")
	t.Setenv("GKG_AGENT_STATE", "off")
	t.Setenv("GKG_SERVER_ADDR", listener.Addr().String())
	t.Setenv("GKG_SERVER_PPROF_ADDR", "")
	t.Setenv("GKG_MEMGRAPH_URI", "invalid://unused")
	var stderr bytes.Buffer
	if code := runServe(nil, &bytes.Buffer{}, &stderr); code != 1 || !strings.Contains(stderr.String(), "address already in use") {
		t.Fatalf("serve exit=%d, stderr=%q, want occupied REST address", code, &stderr)
	}
}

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

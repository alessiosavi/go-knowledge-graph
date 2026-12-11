package main

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/alessiosavi/go-knowledge-graph/internal/chunkvec"
	"github.com/alessiosavi/go-knowledge-graph/internal/config"
	"github.com/alessiosavi/go-knowledge-graph/internal/embed"
	"github.com/alessiosavi/go-knowledge-graph/internal/graph"
	"github.com/alessiosavi/go-knowledge-graph/internal/obs"
	"github.com/alessiosavi/go-knowledge-graph/internal/search"
)

func prepareChunkVectors(ctx context.Context, st *graph.Store, cfg config.Config, emb search.QueryEmbedder, ingestBusy func() bool, evalDense bool, metrics *obs.Metrics) (*chunkvec.Worker, error) {
	c := cfg.ChunkVectors
	serve := ingestBusy != nil
	write := serve && c.Writes() && len(c.Domains) > 0
	var space string
	if provider, ok := emb.(interface{ Space() string }); ok {
		space = provider.Space()
	}
	batch, batchSupported := emb.(embed.ChunkBatcher)
	if write {
		if !batchSupported {
			return nil, fmt.Errorf("chunk vectors: configured embedder lacks bounded document batching")
		}
		if err := batch.ChunkBatchLimits().ValidatePrefix(); err != nil {
			return nil, err
		}
	}
	baseAdmit := chunkvec.Admission(st, c.MemoryLimitMiB, cfg.Embedder.Dim, c.BytesPerVector)
	admit := func(ctx context.Context, entries int) error {
		err := baseAdmit(ctx, entries)
		if err != nil {
			if metrics != nil {
				metrics.ChunkVectorAdmissionRefused()
			}
			slog.WarnContext(ctx, "chunk vector memory admission refused", "err", err)
		}
		return err
	}
	var underfill func()
	if metrics != nil {
		underfill = metrics.ChunkVectorUnderfill
	}
	if err := st.PrepareChunkVectors(ctx, c, space, cfg.Embedder.Dim, serve, evalDense, admit, underfill); err != nil {
		return nil, err
	}
	if !write {
		return nil, nil
	}
	return chunkvec.NewWorker(st, batch, metrics, ingestBusy), nil
}

func startChunkVectorWorker(ctx context.Context, worker *chunkvec.Worker) func() {
	if worker == nil {
		return func() {}
	}
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		worker.Run(ctx)
	}()
	return func() {
		cancel()
		<-done
	}
}

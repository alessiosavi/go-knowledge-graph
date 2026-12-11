package config

import (
	"fmt"
	"slices"

	"github.com/alessiosavi/go-knowledge-graph/internal/domain"
)

const (
	ChunkVectorsOff      = "off"
	ChunkVectorsBackfill = "backfill"
	ChunkVectorsOn       = "on"
	ChunkVectorsPaused   = "paused"
)

type ChunkVectorConfig struct {
	Mode           string   `yaml:"mode"`
	Domains        []string `yaml:"domains"`
	Capacity       int      `yaml:"capacity"`
	MemoryLimitMiB int      `yaml:"memory_limit_mib"`
	BytesPerVector int      `yaml:"bytes_per_vector"`
}

func (c ChunkVectorConfig) Writes() bool {
	return c.Mode == ChunkVectorsOn || c.Mode == ChunkVectorsBackfill
}

func (c ChunkVectorConfig) Reads() bool {
	return c.Mode == ChunkVectorsOn || c.Mode == ChunkVectorsPaused
}

func (c ChunkVectorConfig) validate() error {
	switch c.Mode {
	case "", ChunkVectorsOff, ChunkVectorsBackfill, ChunkVectorsOn, ChunkVectorsPaused:
	default:
		return fmt.Errorf("config: GKG_CHUNK_VECTORS must be off, backfill, on or paused")
	}
	if c.Capacity < 0 || c.MemoryLimitMiB < 0 || c.BytesPerVector < 0 {
		return fmt.Errorf("config: chunk vector capacity, memory limit and bytes per vector must be non-negative")
	}
	for i, slug := range c.Domains {
		if !domain.ValidDomain(slug) || slices.Contains(c.Domains[:i], slug) {
			return fmt.Errorf("config: GKG_CHUNK_VECTORS_DOMAINS requires unique domain slugs, got %q", slug)
		}
	}
	return nil
}

package graph

import (
	"context"
	"crypto/sha256"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/alessiosavi/go-knowledge-graph/internal/config"
	"github.com/alessiosavi/go-knowledge-graph/internal/embed"
	"github.com/neo4j/neo4j-go-driver/v6/neo4j"
)

type ChunkVectorPhase string

const (
	ChunkVectorClearing    ChunkVectorPhase = "clearing"
	ChunkVectorBackfilling ChunkVectorPhase = "backfilling"
	ChunkVectorValidating  ChunkVectorPhase = "validating"
	ChunkVectorReady       ChunkVectorPhase = "ready"
	chunkVectorPrefix                       = "title-newline-text/v1"
	chunkVectorMeta                         = "MATCH (m:GkgMeta {id:'chunk_vectors'})"
	chunkIndexName                          = "chunk_vec"
)

type ChunkVectorState struct {
	Space, TargetGeneration, IndexedGeneration string
	Phase                                      ChunkVectorPhase
	RetryAt                                    time.Time
	TransientFailures                          int
}

func (s ChunkVectorState) Ready() bool {
	return s.Phase == ChunkVectorReady && s.TargetGeneration != "" && s.IndexedGeneration == s.TargetGeneration
}

func ChunkVectorGeneration(space string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(chunkVectorPrefix+"\x00"+space)))
}

type ChunkVectorAdmission func(ctx context.Context, entries int) error

type chunkVectorRuntime struct {
	cfg        config.ChunkVectorConfig
	generation string
	space      string
	dimension  int
	admit      ChunkVectorAdmission
	read       bool
	eval       bool
	underfill  func()
}

// CheckChunkVectorSpace must run before recording the shared embedding-space
// marker. An established chunk vector space also fences starts in off mode.
func (s *Store) CheckChunkVectorSpace(ctx context.Context, space string) error {
	state, err := s.ChunkVectorState(ctx)
	if err != nil {
		return err
	}
	return state.checkSpace(space)
}

func (state ChunkVectorState) checkSpace(space string) error {
	if state.Space != "" && space != "" && state.Space != space {
		return fmt.Errorf("graph: chunk vectors use embedding space %q, configured %q; a shared embedding index migration is required", state.Space, space)
	}
	return nil
}

func (s *Store) ChunkVectorState(ctx context.Context) (ChunkVectorState, error) {
	rows, err := s.runRead(ctx, chunkVectorMeta+chunkStateColumns, nil)
	return chunkStateFromRows(rows), err
}

const chunkStateColumns = `
RETURN m.space AS space, m.target_generation AS target,
       m.indexed_generation AS indexed, m.phase AS phase,
       m.retry_at AS retry_at, m.transient_failures AS transient_failures`

func chunkStateFromRows(rows []*neo4j.Record) ChunkVectorState {
	if len(rows) == 0 {
		return ChunkVectorState{}
	}
	r := rows[0]
	state := ChunkVectorState{
		Space: getString(r, "space"), TargetGeneration: getString(r, "target"),
		IndexedGeneration: getString(r, "indexed"), Phase: ChunkVectorPhase(getString(r, "phase")),
		TransientFailures: getInt(r, "transient_failures"),
	}
	if retry := getInt(r, "retry_at"); retry > 0 {
		state.RetryAt = time.UnixMilli(int64(retry))
	}
	return state
}

// PrepareChunkVectors runs once before serving reads or starting workers.
// Frozen eval callers pass write=false and never provision a missing index.
func (s *Store) PrepareChunkVectors(ctx context.Context, cfg config.ChunkVectorConfig, space string, dim int, write, eval bool, admit ChunkVectorAdmission, underfill func()) error {
	state, err := s.ChunkVectorState(ctx)
	if err != nil {
		return err
	}
	if err := state.checkSpace(space); err != nil {
		return err
	}
	if len(cfg.Domains) == 0 || !write && !eval && !cfg.Reads() {
		return nil
	}
	if space == "" || dim <= 0 || admit == nil {
		return fmt.Errorf("graph: chunk vectors require a configured shared embedder and memory admission")
	}
	cfg.Domains = slices.Clone(cfg.Domains)
	s.chunkVectors = chunkVectorRuntime{
		cfg: cfg, generation: ChunkVectorGeneration(space), space: space, dimension: dim, admit: admit, underfill: underfill,
	}
	if state.Phase == "" && !write {
		return nil
	}
	if state.Phase != "" {
		switch state.Phase {
		case ChunkVectorClearing, ChunkVectorBackfilling, ChunkVectorValidating, ChunkVectorReady:
		default:
			return fmt.Errorf("graph: unknown chunk vector phase %q", state.Phase)
		}
		if state.TargetGeneration != s.chunkVectors.generation {
			return fmt.Errorf("graph: chunk vector target generation %q differs from prefix generation %q; use the documented clearing procedure", state.TargetGeneration, s.chunkVectors.generation)
		}
	}
	capacity, err := s.chunkVectorIndexCapacity(ctx)
	if err != nil {
		return err
	}
	if capacity > 0 {
		if err := admit(ctx, capacity); err != nil {
			return fmt.Errorf("graph: admit chunk_vec on restart: %w", err)
		}
	} else if state.Phase == "" {
		if err := s.EnsureChunkVectorIndex(ctx); err != nil {
			return err
		}
	} else if state.Phase != ChunkVectorClearing {
		return fmt.Errorf("graph: chunk_vec missing in phase %q; maintenance is required", state.Phase)
	}
	if state.Phase == "" {
		err = s.runWrite(ctx, `
MERGE (m:GkgMeta {id:'chunk_vectors'})
ON CREATE SET m.space=$space, m.target_generation=$generation, m.phase='backfilling'`,
			map[string]any{"space": space, "generation": s.chunkVectors.generation})
		if err != nil {
			return err
		}
	}
	s.chunkVectors.read = cfg.Reads()
	s.chunkVectors.eval = eval
	return nil
}

func (s *Store) chunkVectorIndexCapacity(ctx context.Context) (int, error) {
	rows, err := s.runRead(ctx, "SHOW VECTOR INDEX INFO", nil)
	if err != nil {
		return 0, fmt.Errorf("graph: inspect chunk_vec: %w", err)
	}
	for _, row := range rows {
		if getString(row, "index_name") != chunkIndexName {
			continue
		}
		got := getInt(row, "dimension")
		if getString(row, "label") != ":Chunk" || getString(row, "property") != "embedding" ||
			got != s.chunkVectors.dimension || getString(row, "metric") != "cos" || getString(row, "scalar_kind") != "f16" {
			return 0, fmt.Errorf("graph: chunk_vec must index :Chunk(embedding) with dimension %d, cos and f16 (found dimension %d)", s.chunkVectors.dimension, got)
		}
		if capacity := getInt(row, "capacity"); capacity > 0 {
			return capacity, nil
		}
		return 0, fmt.Errorf("graph: invalid chunk_vec capacity")
	}
	return 0, nil
}

func (s *Store) EnsureChunkVectorIndex(ctx context.Context) error {
	capacity, err := s.chunkVectorIndexCapacity(ctx)
	if err != nil || capacity > 0 {
		return err
	}
	rt := s.chunkVectors
	if rt.cfg.Capacity <= 0 {
		return fmt.Errorf("graph: creating chunk_vec requires GKG_CHUNK_VECTORS_CAPACITY")
	}
	if err := rt.admit(ctx, rt.cfg.Capacity); err != nil {
		return fmt.Errorf("graph: admit chunk_vec creation: %w", err)
	}
	ddl := fmt.Sprintf(`CREATE VECTOR INDEX chunk_vec ON :Chunk(embedding)
WITH CONFIG {"dimension": %d, "capacity": %d, "metric": "cos", "scalar_kind": "f16"}`, rt.dimension, rt.cfg.Capacity)
	if err := s.runAuto(ctx, ddl, nil); err != nil {
		return fmt.Errorf("graph: create chunk_vec: %w", err)
	}
	capacity, err = s.chunkVectorIndexCapacity(ctx)
	if err == nil && capacity == 0 {
		return fmt.Errorf("graph: chunk_vec missing after create")
	}
	return err
}

// ChunkVectorMemoryBytes reads total tracked Memgraph memory, including the
// existing indexes. Missing or unknown units fail admission closed.
func (s *Store) ChunkVectorMemoryBytes(ctx context.Context) (int64, error) {
	rows, err := s.runRead(ctx, "SHOW STORAGE INFO", nil)
	if err != nil {
		return 0, err
	}
	for _, row := range rows {
		if len(row.Keys) != 2 || row.Values[0] != "memory_tracked" {
			continue
		}
		return parseTrackedMemory(getString(row, row.Keys[1]))
	}
	return 0, fmt.Errorf("graph: SHOW STORAGE INFO did not report memory_tracked")
}

func parseTrackedMemory(value string) (int64, error) {
	units := []struct {
		suffix string
		bytes  float64
	}{
		{"GiB", 1 << 30}, {"MiB", 1 << 20}, {"KiB", 1 << 10},
		{"GB", 1 << 30}, {"MB", 1 << 20}, {"KB", 1 << 10},
		{"B", 1}, {"", 1},
	}
	value = strings.TrimSpace(value)
	for _, unit := range units {
		number, ok := strings.CutSuffix(value, unit.suffix)
		if !ok {
			continue
		}
		n, err := strconv.ParseFloat(strings.TrimSpace(number), 64)
		if err != nil || n < 0 {
			break
		}
		if unit.bytes > 1 {
			// Printed units may be rounded. Reserve one unit for them.
			n++
		}
		size := math.Ceil(n * unit.bytes)
		if size < float64(math.MaxInt64) {
			return int64(size), nil
		}
		break
	}
	return 0, fmt.Errorf("graph: unrecognized tracked memory format %q", value)
}

func (s *Store) ObserveChunkDenseUnderfill() {
	if observe := s.chunkVectors.underfill; observe != nil {
		observe()
	}
}

func (s *Store) AdmitChunkVectorBatch(ctx context.Context, entries int) error {
	capacity, err := s.chunkVectorIndexCapacity(ctx)
	if err != nil {
		return err
	}
	if capacity <= 0 {
		return fmt.Errorf("graph: chunk_vec is missing")
	}
	// A single write can trigger a resize. Reserve another index's capacity
	// at the current size while the pinned lifecycle is being measured.
	return s.chunkVectors.admit(ctx, capacity+entries)
}

func chunkVectorInput(title, text, space string) (string, string) {
	input := strings.ToValidUTF8(title+"\n"+text, "\uFFFD")
	if len(input) > embed.ChunkInputBytes {
		end := embed.ChunkInputBytes
		for input[end]&0xc0 == 0x80 {
			end--
		}
		input = input[:end]
	}
	fingerprint := fmt.Sprintf("%x", sha256.Sum256([]byte(chunkVectorPrefix+"\x00"+space+"\x00"+input)))
	return input, fingerprint
}

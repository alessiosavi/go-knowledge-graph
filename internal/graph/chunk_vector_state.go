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
	chunkVectorMarker                       = "(m:GkgMeta {id:'chunk_vectors'})"
	chunkIndexName                          = "chunk_vec"
)

// Project the marker with WITH m before a separate MATCH. Memgraph can
// otherwise plan a hash join that drops valid rows from independent patterns.
const chunkVectorMeta = "MATCH " + chunkVectorMarker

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
	write      bool
	read       bool
	eval       bool
	underfill  func()
}

// CheckChunkVectorSpace must run before recording the shared embedding-space
// marker when chunk vectors are enabled.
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

// PrepareChunkVectors runs before reads or worker startup. Only serve provisions
// storage. Other callers can configure reads of a published generation.
func (s *Store) PrepareChunkVectors(ctx context.Context, cfg config.ChunkVectorConfig, space string, dim int, serving, eval bool, admit ChunkVectorAdmission, underfill func()) error {
	enabled := cfg.Mode != "" && cfg.Mode != config.ChunkVectorsOff
	if !enabled && !eval {
		return nil
	}
	state, err := s.ChunkVectorState(ctx)
	if err != nil {
		return err
	}
	if err := state.checkSpace(space); err != nil {
		if !enabled {
			return nil
		}
		return err
	}
	write := serving && cfg.Writes() && len(cfg.Domains) > 0
	if len(cfg.Domains) == 0 || !write && !eval && !cfg.Reads() || !write && state.Phase == "" {
		return nil
	}
	if space == "" || dim <= 0 || admit == nil {
		return fmt.Errorf("graph: chunk vectors require a configured shared embedder and memory admission")
	}
	rt := chunkVectorRuntime{
		cfg: cfg, generation: ChunkVectorGeneration(space), space: space, dimension: dim, admit: admit,
		write: write, read: cfg.Reads(), eval: eval, underfill: underfill,
	}
	rt.cfg.Domains = slices.Clone(cfg.Domains)
	switch state.Phase {
	case "", ChunkVectorClearing, ChunkVectorBackfilling, ChunkVectorValidating, ChunkVectorReady:
	default:
		return fmt.Errorf("graph: unknown chunk vector phase %q", state.Phase)
	}
	if state.Phase != "" && state.TargetGeneration != rt.generation {
		if !enabled {
			return nil
		}
		return fmt.Errorf("graph: chunk vector target generation %q differs from prefix generation %q; use the documented clearing procedure", state.TargetGeneration, rt.generation)
	}
	s.chunkVectors = rt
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
		return s.runWrite(ctx, `
MERGE `+chunkVectorMarker+`
ON CREATE SET m.space=$space, m.target_generation=$generation, m.phase='backfilling'`,
			map[string]any{"space": space, "generation": rt.generation})
	}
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
	if !s.chunkVectors.write {
		return fmt.Errorf("graph: chunk_vec provisioning requires the serving writer")
	}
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
	return trackedMemoryBytes(rows)
}

func trackedMemoryBytes(rows []*neo4j.Record) (int64, error) {
	var display string
	for _, row := range rows {
		if len(row.Keys) != 2 || row.Values[0] != "memory_tracked" && row.Values[0] != "memory_tracked_bytes" {
			continue
		}
		switch value := row.Values[1].(type) {
		case int64:
			if value >= 0 {
				return value, nil
			}
		case string:
			display = value
		}
	}
	if display != "" {
		return parseTrackedMemory(display)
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
		number = strings.TrimSpace(number)
		if unit.bytes == 1 {
			if n, err := strconv.ParseInt(number, 10, 64); err == nil && n >= 0 {
				return n, nil
			}
		}
		n, err := strconv.ParseFloat(number, 64)
		if err != nil || n < 0 {
			break
		}
		if unit.bytes > 1 {
			// The formatter rounds to the nearest displayed decimal.
			_, decimals, _ := strings.Cut(number, ".")
			n += 0.5 * math.Pow10(-len(decimals))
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

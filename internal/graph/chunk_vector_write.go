package graph

import (
	"context"
	"fmt"
	"time"

	"github.com/alessiosavi/go-knowledge-graph/internal/embed"
	"github.com/neo4j/neo4j-go-driver/v6/neo4j"
)

const ChunkVectorMaxAttempts = 3

type ChunkVectorInput struct {
	ID, Text, Fingerprint string
	Attempts              int
}

type ChunkVectorResult struct {
	ChunkVectorInput
	Vector           []float64
	PermanentFailure bool
}

type ChunkVectorStats struct {
	Eligible, Embedded, Pending, Parked int
}

func (s ChunkVectorStats) Validated() bool {
	return s.Eligible > 0 && float64(s.Embedded)/float64(s.Eligible) >= 0.99
}

const chunkHasVectorState = `(ch.embedding IS NOT NULL OR ch.embed_generation IS NOT NULL OR
      ch.embed_input_sha256 IS NOT NULL OR ch.embed_failed_generation IS NOT NULL)`

const clearChunkVector = `
SET ch.embedding = null, ch.embed_input_sha256 = null, ch.embed_generation = null,
    ch.embed_failed_sha256 = null, ch.embed_failed_generation = null, ch.embed_failure_attempts = null
`

const chunkEligible = `d.status <> 'superseded' AND d.domain IN $approved AND ch.doc_id = d.id AND ch.text <> ''`
const chunkIndexed = `coalesce(ch.embed_generation, '') = $generation AND ch.embed_input_sha256 IS NOT NULL AND ch.embedding IS NOT NULL`
const chunkParked = `coalesce(ch.embed_failed_generation, '') = $generation AND ch.embed_failed_sha256 IS NOT NULL AND coalesce(ch.embed_failure_attempts, 0) >= $max_attempts`
const chunkWritable = `m.target_generation = $generation AND
	(m.phase = 'backfilling' OR (m.phase = 'ready' AND m.indexed_generation = $generation))`

func (s *Store) chunkWriteParams(generation string) map[string]any {
	return map[string]any{"approved": s.chunkVectors.cfg.Domains, "generation": generation, "max_attempts": ChunkVectorMaxAttempts}
}

func (s *Store) writesChunkVectors(generation string) bool {
	rt := s.chunkVectors
	return rt.cfg.Writes() && len(rt.cfg.Domains) > 0 && generation != "" && generation == rt.generation
}

func (s *Store) PendingChunkVectors(ctx context.Context, generation, after string, limit int) ([]ChunkVectorInput, error) {
	if !s.writesChunkVectors(generation) || limit <= 0 {
		return nil, nil
	}
	params := s.chunkWriteParams(generation)
	params["after"], params["limit"] = after, min(256, limit)
	rows, err := s.runRead(ctx, chunkVectorMeta+`
WHERE `+chunkWritable+`
MATCH (d:Document)-[:HAS_CHUNK]->(ch:Chunk)
WHERE ch.id > $after AND `+chunkEligible+` AND NOT (`+chunkIndexed+`) AND NOT (`+chunkParked+`)
RETURN `+chunkInputColumns+` ORDER BY id LIMIT $limit`, params)
	return chunkInputs(rows, s.chunkVectors.space), err
}

const chunkInputColumns = `ch.id AS id, d.title AS title, ch.text AS text,
       ch.embed_failed_sha256 AS failed_fingerprint,
       CASE WHEN ch.embed_failed_generation = $generation THEN coalesce(ch.embed_failure_attempts,0) ELSE 0 END AS attempts`

func chunkInputs(rows []*neo4j.Record, space string) []ChunkVectorInput {
	out := make([]ChunkVectorInput, 0, len(rows))
	for _, row := range rows {
		text, fingerprint := chunkVectorInput(getString(row, "title"), getString(row, "text"), space)
		input := ChunkVectorInput{ID: getString(row, "id"), Text: text, Fingerprint: fingerprint}
		if getString(row, "failed_fingerprint") == fingerprint {
			input.Attempts = getInt(row, "attempts")
		}
		out = append(out, input)
	}
	return out
}

const chunkClaimQuery = chunkVectorMeta + `
WHERE ` + chunkWritable + `
UNWIND $ids AS id
MATCH (ch:Chunk {id:id})<-[:HAS_CHUNK]-(d:Document)
WHERE ` + chunkEligible + ` AND NOT (` + chunkIndexed + `) AND NOT (` + chunkParked + `)
RETURN ` + chunkInputColumns

func chunkClaimIDs(claims []ChunkVectorInput) []string {
	ids := make([]string, len(claims))
	for i, claim := range claims {
		ids[i] = claim.ID
	}
	return ids
}

func matchingChunkClaims(claims []ChunkVectorInput, rows []*neo4j.Record, space string) map[string]ChunkVectorInput {
	live := make(map[string]ChunkVectorInput, len(rows))
	for _, input := range chunkInputs(rows, space) {
		live[input.ID] = input
	}
	for _, claim := range claims {
		if current, ok := live[claim.ID]; ok && current.Fingerprint != claim.Fingerprint {
			delete(live, claim.ID)
		}
	}
	return live
}

// DispatchChunkVectors reclaims matching inputs at the dispatch boundary.
// Moves or rewrites since selection discard the claim before the provider call.
func (s *Store) DispatchChunkVectors(ctx context.Context, generation string, claims []ChunkVectorInput) ([]ChunkVectorInput, error) {
	if !s.writesChunkVectors(generation) || len(claims) == 0 {
		return nil, nil
	}
	// The mutation lock orders the dispatch check with document moves and
	// rewrites. Hold it only for the recheck, never for the provider call.
	if !s.mu.TryLock() {
		return nil, nil
	}
	defer s.mu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, 350*time.Millisecond)
	defer cancel()
	params := s.chunkWriteParams(generation)
	params["ids"] = chunkClaimIDs(claims)
	rows, err := s.runRead(ctx, chunkClaimQuery, params)
	if err != nil {
		return nil, err
	}
	live := matchingChunkClaims(claims, rows, s.chunkVectors.space)
	out := make([]ChunkVectorInput, 0, len(live))
	for _, claim := range claims {
		if current, ok := live[claim.ID]; ok {
			out = append(out, current)
		}
	}
	return out, nil
}

// CommitChunkVectors compares the live input, approval and generation in the
// transaction that publishes the vector or updates its permanent failure state.
func (s *Store) CommitChunkVectors(ctx context.Context, generation string, batch []ChunkVectorResult) (int, error) {
	if !s.writesChunkVectors(generation) || len(batch) == 0 {
		return 0, nil
	}
	claims := make([]ChunkVectorInput, len(batch))
	vectors := 0
	for i, result := range batch {
		claims[i] = result.ChunkVectorInput
		if result.PermanentFailure {
			continue
		}
		if !embed.ValidChunkVector(result.Vector, s.chunkVectors.dimension) {
			return 0, fmt.Errorf("graph: invalid chunk embedding for %s", result.ID)
		}
		vectors++
	}

	count := 0
	err := s.runWriteTxLocked(ctx, func(tx neo4j.ManagedTransaction) error {
		count = 0
		params := s.chunkWriteParams(generation)
		params["ids"] = chunkClaimIDs(claims)
		rows, err := txRows(ctx, tx, chunkClaimQuery, params)
		if err != nil {
			return err
		}
		live := matchingChunkClaims(claims, rows, s.chunkVectors.space)
		if len(live) == 0 {
			return nil
		}
		if vectors > 0 {
			if err := s.AdmitChunkVectorBatch(ctx, vectors); err != nil {
				return err
			}
		}

		successes := make([]map[string]any, 0, vectors)
		failures := make([]map[string]any, 0, len(batch)-vectors)
		for _, result := range batch {
			input, ok := live[result.ID]
			if !ok {
				continue
			}
			if result.PermanentFailure {
				failures = append(failures, map[string]any{"id": input.ID, "sha": input.Fingerprint, "attempts": input.Attempts + 1})
				continue
			}
			successes = append(successes, map[string]any{"id": input.ID, "sha": input.Fingerprint, "vector": result.Vector})
		}
		if len(successes) > 0 {
			if err := txRun(ctx, tx, `
UNWIND $entries AS entry
MATCH (ch:Chunk {id:entry.id})
SET ch.embedding=entry.vector, ch.embed_input_sha256=entry.sha, ch.embed_generation=$generation,
    ch.embed_failed_sha256=null, ch.embed_failed_generation=null, ch.embed_failure_attempts=null`,
				map[string]any{"entries": successes, "generation": generation}); err != nil {
				return err
			}
		}
		if len(failures) > 0 {
			if err := txRun(ctx, tx, `
UNWIND $entries AS entry
MATCH (ch:Chunk {id:entry.id})
SET ch.embed_failed_sha256=entry.sha, ch.embed_failed_generation=$generation, ch.embed_failure_attempts=entry.attempts`,
				map[string]any{"entries": failures, "generation": generation}); err != nil {
				return err
			}
		}
		count = len(successes) + len(failures)
		return nil
	})
	return count, err
}

func (s *Store) RecordChunkVectorBackoff(ctx context.Context, generation string, until time.Time, failures int) error {
	if !s.writesChunkVectors(generation) {
		return nil
	}
	var retryAt any
	if !until.IsZero() {
		retryAt = until.UnixMilli()
	}
	return s.runWrite(ctx, chunkVectorMeta+` WHERE `+chunkWritable+`
SET m.retry_at=$retry_at, m.transient_failures=$failures`,
		map[string]any{"generation": generation, "retry_at": retryAt, "failures": failures})
}

func (s *Store) ClearChunkVectorBatch(ctx context.Context, generation string, limit int) (bool, error) {
	if !s.writesChunkVectors(generation) {
		return false, nil
	}
	var cleared int
	err := s.runWriteTxLocked(ctx, func(tx neo4j.ManagedTransaction) error {
		rows, err := txRows(ctx, tx, chunkVectorMeta+`
WHERE m.phase='clearing' AND m.target_generation=$generation
MATCH (ch:Chunk)
WHERE `+chunkHasVectorState+`
WITH ch LIMIT $limit
`+clearChunkVector+` RETURN count(ch) AS cleared`, map[string]any{"generation": generation, "limit": min(1000, limit)})
		if err == nil && len(rows) > 0 {
			cleared = getInt(rows[0], "cleared")
		}
		return err
	})
	return cleared == 0 && err == nil, err
}

func (s *Store) ChunkVectorStats(ctx context.Context, generation string) (ChunkVectorStats, error) {
	rows, err := s.runRead(ctx, chunkStatsQuery, s.chunkWriteParams(generation))
	return chunkStatsFromRows(rows), err
}

const chunkStatsQuery = `
MATCH (d:Document)-[:HAS_CHUNK]->(ch:Chunk)
WHERE ` + chunkEligible + `
WITH CASE WHEN ` + chunkIndexed + ` THEN 1 ELSE 0 END AS embedded,
     CASE WHEN ` + chunkParked + ` THEN 1 ELSE 0 END AS parked
RETURN count(*) AS eligible, sum(embedded) AS embedded,
       sum(CASE WHEN embedded = 0 THEN parked ELSE 0 END) AS parked`

func chunkStatsFromRows(rows []*neo4j.Record) ChunkVectorStats {
	if len(rows) == 0 {
		return ChunkVectorStats{}
	}
	r := rows[0]
	stats := ChunkVectorStats{Eligible: getInt(r, "eligible"), Embedded: getInt(r, "embedded"), Parked: getInt(r, "parked")}
	stats.Pending = stats.Eligible - stats.Embedded - stats.Parked
	return stats
}

func (s *Store) AdvanceChunkVectorPhase(ctx context.Context, generation string, old, next ChunkVectorPhase) error {
	if !s.writesChunkVectors(generation) {
		return nil
	}
	switch {
	case old == ChunkVectorClearing && next == ChunkVectorBackfilling:
	case old == ChunkVectorBackfilling && next == ChunkVectorValidating:
	case old == ChunkVectorValidating && (next == ChunkVectorBackfilling || next == ChunkVectorReady):
	default:
		return fmt.Errorf("graph: invalid chunk vector transition %s to %s", old, next)
	}
	return s.runWriteTxLocked(ctx, func(tx neo4j.ManagedTransaction) error {
		params := s.chunkWriteParams(generation)
		params["old"], params["next"] = string(old), string(next)
		if next == ChunkVectorReady {
			rows, err := txRows(ctx, tx, chunkStatsQuery, params)
			if err != nil {
				return err
			}
			if !chunkStatsFromRows(rows).Validated() {
				params["next"] = string(ChunkVectorBackfilling)
			}
		}
		return txRun(ctx, tx, chunkVectorMeta+`
WHERE m.phase=$old AND m.target_generation=$generation
SET m.phase=$next, m.indexed_generation=CASE WHEN $next='ready' THEN $generation ELSE null END,
    m.retry_at=null, m.transient_failures=null`, params)
	})
}

// ChunkVectorIngestBusy bounds the ingest check to a single active document.
func (s *Store) ChunkVectorIngestBusy(ctx context.Context) (bool, error) {
	rows, err := s.runRead(ctx, `
MATCH (d:Document)
WHERE NOT d.status IN $terminal
RETURN d.id AS id LIMIT 1`, map[string]any{"terminal": terminalStatuses})
	return len(rows) != 0, err
}

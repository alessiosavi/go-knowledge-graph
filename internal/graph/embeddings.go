package graph

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/neo4j/neo4j-go-driver/v6/neo4j"
)

// entityVectorIndexName is the vector index over :Entity(embedding).
const entityVectorIndexName = "entity_vec"

// vectorIndexCapacity caps the indexed entity count (design default).
const vectorIndexCapacity = 10_000

// EnsureVectorIndex creates the entity vector index idempotently. An
// existing index with a different dimension is an actionable error: the
// stored vectors would not be indexable. DDL runs in autocommit like the
// other schema manipulation.
func (s *Store) EnsureVectorIndex(ctx context.Context, dim int) error {
	if dim <= 0 {
		return fmt.Errorf("graph: vector index: dimension %d must be positive", dim)
	}
	index, err := s.entityVectorIndex(ctx)
	if err != nil {
		return err
	}
	if index != nil {
		if existing := getInt(index, "dimension"); existing != dim {
			return fmt.Errorf("graph: vector index %s exists with dimension %d, want %d", entityVectorIndexName, existing, dim)
		}
		return nil
	}
	defer s.entityReadiness.Store(nil)
	ddl := fmt.Sprintf(`CREATE VECTOR INDEX %s ON :Entity(embedding) WITH CONFIG {"dimension": %d, "capacity": %d, "metric": "cos"}`,
		entityVectorIndexName, dim, vectorIndexCapacity)
	if err := s.runAuto(ctx, ddl, nil); err != nil {
		if strings.Contains(err.Error(), "already exists") {
			return nil
		}
		return fmt.Errorf("graph: create vector index: %w", err)
	}
	return nil
}

func (s *Store) entityVectorIndex(ctx context.Context) (*neo4j.Record, error) {
	rows, err := s.runRead(ctx, "SHOW VECTOR INDEX INFO", nil)
	if err != nil {
		return nil, fmt.Errorf("graph: inspect entity_vec: %w", err)
	}
	for _, row := range rows {
		if getString(row, "index_name") == entityVectorIndexName {
			return row, nil
		}
	}
	return nil, nil
}

type entityReady struct {
	space string
	until time.Time
}

// Cache positive probes only. Empty indexes can become usable during ingest.
func (s *Store) EntityVectorEligible(ctx context.Context, space string) (bool, error) {
	cached := s.entityReadiness.Load()
	if cached != nil && cached.space == space && time.Now().Before(cached.until) {
		return true, nil
	}
	index, err := s.entityVectorIndex(ctx)
	if err != nil || index == nil || getInt(index, "size") <= 0 {
		return false, err
	}
	if sep := strings.LastIndexByte(space, '|'); sep >= 0 {
		if dim, err := strconv.Atoi(space[sep+1:]); err == nil && dim > 0 && getInt(index, "dimension") != dim {
			return false, nil
		}
	}
	s.entityReadiness.CompareAndSwap(cached, &entityReady{space, time.Now().Add(30 * time.Second)})
	return true, nil
}

// EntityVectorRound filters and projects candidates within the index read.
func (s *Store) EntityVectorRound(ctx context.Context, vec []float64, depth int, scope Scope, limit int) ([]EntitySearchRow, error) {
	recs, err := s.runRead(ctx, `
 CALL vector_search.search('entity_vec',$depth,$vec) YIELD node,distance
 WITH node,distance WHERE $all OR node.domain IN $domains
 RETURN node.id AS id,node.name AS name,node.type AS type,node.domain AS domain,
 coalesce(node.mention_count,0) AS mention_count, distance
 ORDER BY distance,id LIMIT $limit`, map[string]any{"vec": vec, "all": scope.All(), "domains": scope.Domains, "depth": depth, "limit": limit})
	if err != nil {
		s.entityReadiness.Store(nil)
		return nil, err
	}
	return entitySearchRows(recs), nil
}

// SetEntityEmbeddings stores a batch of entity embeddings inside one
// transaction and reports how many ids did not match a live entity (a
// concurrent delete is not an error). ids and vecs must align; every
// vector must be non-empty.
func (s *Store) SetEntityEmbeddings(ctx context.Context, ids []string, vecs [][]float64) (int, error) {
	if len(ids) != len(vecs) {
		return 0, fmt.Errorf("graph: set entity embeddings: %d ids for %d vectors", len(ids), len(vecs))
	}
	if len(ids) == 0 {
		return 0, nil
	}
	rows := make([]map[string]any, 0, len(ids))
	for i, id := range ids {
		if len(vecs[i]) == 0 {
			return 0, fmt.Errorf("graph: set entity embeddings: empty vector for %s", id)
		}
		rows = append(rows, map[string]any{"id": id, "vec": vecs[i]})
	}
	matched := 0
	err := s.runWriteTx(ctx, func(tx neo4j.ManagedTransaction) error {
		res, err := tx.Run(ctx, `
UNWIND $rows AS row
MATCH (e:Entity {id: row.id})
SET e.embedding = row.vec
RETURN count(e) AS matched`, map[string]any{"rows": rows})
		if err != nil {
			return fmt.Errorf("graph: set entity embeddings: %w", err)
		}
		recs, err := res.Collect(ctx)
		if err != nil {
			return fmt.Errorf("graph: set entity embeddings: %w", err)
		}
		if len(recs) > 0 {
			matched = getInt(recs[0], "matched")
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return len(ids) - matched, nil
}

// SetEntityEmbedding stores the entity's embedding vector in one write;
// ErrNotFound when the entity does not exist. The vector index must already
// cover the vector's dimension (EnsureVectorIndex).
func (s *Store) SetEntityEmbedding(ctx context.Context, id string, vec []float64) error {
	if len(vec) == 0 {
		return errors.New("graph: empty embedding vector")
	}
	return s.runWriteTx(ctx, func(tx neo4j.ManagedTransaction) error {
		res, err := tx.Run(ctx, "MATCH (e:Entity {id: $id}) SET e.embedding = $vec RETURN 1",
			map[string]any{"id": id, "vec": vec})
		if err != nil {
			return fmt.Errorf("graph: set entity embedding: %w", err)
		}
		recs, err := res.Collect(ctx)
		if err != nil {
			return fmt.Errorf("graph: set entity embedding: %w", err)
		}
		if len(recs) == 0 {
			return fmt.Errorf("graph: entity %s: %w", id, ErrNotFound)
		}
		return nil
	})
}

// embeddingSpaceMetaID identifies the single :GkgMeta marker node recording
// the active embedding space.
const embeddingSpaceMetaID = "embedding_space"

// SetEmbeddingSpace records the active embedding space
// ("provider|model|dim") in the :GkgMeta marker node and returns the
// previously recorded value ("" when none). Warn-only tripwire: two
// providers can share a dimension, so the vector index itself cannot
// detect a source switch and stored vectors would silently mix spaces.
func (s *Store) SetEmbeddingSpace(ctx context.Context, space string) (string, error) {
	// The marker carries a unique constraint, so in a concurrent MERGE race
	// the loser fails with a constraint violation; one retry re-runs the
	// MERGE, which then matches the winner's node.
	defer s.entityReadiness.Store(nil)
	var previous string
	var err error
	for attempt := 0; attempt < 2; attempt++ {
		previous, err = s.setEmbeddingSpaceOnce(ctx, space)
		if err == nil {
			return previous, nil
		}
		if !isConstraintViolation(err) {
			return "", err
		}
	}
	return "", err
}

// setEmbeddingSpaceOnce is one MERGE attempt of SetEmbeddingSpace.
func (s *Store) setEmbeddingSpaceOnce(ctx context.Context, space string) (string, error) {
	previous := ""
	err := s.runWriteTx(ctx, func(tx neo4j.ManagedTransaction) error {
		res, err := tx.Run(ctx, `
MERGE (m:GkgMeta {id: $id})
WITH m, coalesce(m.space, "") AS previous
SET m.space = $space
RETURN previous`, map[string]any{"id": embeddingSpaceMetaID, "space": space})
		if err != nil {
			return fmt.Errorf("graph: set embedding space: %w", err)
		}
		recs, err := res.Collect(ctx)
		if err != nil {
			return fmt.Errorf("graph: set embedding space: %w", err)
		}
		if len(recs) > 0 {
			previous = getString(recs[0], "previous")
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	return previous, nil
}

// isConstraintViolation reports whether err is a unique-constraint race
// failure (both vendors spell it out in the message or error code).
func isConstraintViolation(err error) bool {
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "constraint") || strings.Contains(msg, "unique")
}

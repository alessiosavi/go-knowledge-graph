package graph

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/neo4j/neo4j-go-driver/v6/neo4j"
)

// HoldChunkVectorWorkerLease acquires or renews the single sender's lease.
// Database time governs expiry for both workers and dispatch checks.
func (s *Store) HoldChunkVectorWorkerLease(ctx context.Context, owner string) (bool, error) {
	var held bool
	err := s.runWriteTxLocked(ctx, func(tx neo4j.ManagedTransaction) error {
		rows, err := txRows(ctx, tx, chunkVectorMeta+`
WHERE m.worker_owner=$owner OR coalesce(m.worker_until,0) <= timestamp()
SET m.worker_owner=$owner, m.worker_until=timestamp()+60000
RETURN m.worker_owner AS owner`, map[string]any{"owner": owner})
		held = len(rows) == 1
		return err
	})
	return held && err == nil, err
}

func (s *Store) ReleaseChunkVectorWorkerLease(ctx context.Context, owner string) error {
	return s.runWriteTxLocked(ctx, func(tx neo4j.ManagedTransaction) error {
		return txRun(ctx, tx, chunkVectorMeta+` WHERE m.worker_owner=$owner
SET m.worker_owner=null, m.worker_until=null`, map[string]any{"owner": owner})
	})
}

// DispatchChunkVectors rechecks approval and the sender's lease, then calls
// send with the live inputs. Send reports the transport handoff through its
// callback. The mutation lock is released at handoff, or if the send aborts.
// The result lists documents whose approval may have changed across processes.
func (s *Store) DispatchChunkVectors(ctx context.Context, generation, owner string, claims []ChunkVectorInput, send func([]ChunkVectorInput, func())) ([]string, error) {
	if !s.writesChunkVectors(generation) || len(claims) == 0 {
		return nil, nil
	}
	var docs []map[string]any
	handedOff, err := s.withChunkDispatchLock(func(handoff func()) error {
		params := s.chunkWriteParams(generation)
		params["ids"], params["owner"] = chunkClaimIDs(claims), owner
		// Leave at least a full step budget before the next worker can
		// take over, even if this worker spent time selecting a batch.
		readCtx, cancel := context.WithTimeout(ctx, 350*time.Millisecond)
		rows, err := s.runRead(readCtx, chunkVectorMeta+`
WHERE `+chunkWritable+` AND m.worker_owner=$owner AND m.worker_until >= timestamp()+30000
`+chunkClaimMatches+`
RETURN `+chunkInputColumns+`, d.id AS doc`, params)
		cancel()
		if err != nil {
			return err
		}
		live := matchingChunkClaims(claims, rows, s.chunkVectors.space)
		inputs := make([]ChunkVectorInput, 0, len(live))
		for _, claim := range claims {
			if current, ok := live[claim.ID]; ok {
				inputs = append(inputs, current)
			}
		}
		if len(inputs) == 0 || ctx.Err() != nil {
			return ctx.Err()
		}
		seen := map[string]bool{}
		for _, row := range rows {
			input, ok := live[getString(row, "id")]
			if !ok {
				continue
			}
			doc := getString(row, "doc")
			if !seen[doc] {
				docs = append(docs, map[string]any{
					"id": doc, "dispatch": input.dispatchEpoch, "approval": input.approvalEpoch,
				})
				seen[doc] = true
			}
		}
		send(inputs, handoff)
		return nil
	})
	if err != nil || !handedOff {
		return nil, err
	}
	return s.auditChunkDispatch(ctx, docs), nil
}

func (s *Store) withChunkDispatchLock(send func(handoff func()) error) (bool, error) {
	if !s.mu.TryLock() {
		return false, nil
	}
	var release sync.Once
	unlock := func() { release.Do(s.mu.Unlock) }
	defer unlock()
	handedOff := false
	err := send(func() {
		release.Do(func() {
			handedOff = true
			s.mu.Unlock()
		})
	})
	unlock()
	return handedOff, err
}

func (s *Store) auditChunkDispatch(ctx context.Context, docs []map[string]any) []string {
	auditCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
	defer cancel()
	rows, err := s.runRead(auditCtx, `
UNWIND $docs AS sent
OPTIONAL MATCH (d:Document {id:sent.id})
OPTIONAL MATCH (m:GkgMeta {id:'chunk_vectors'})
WITH sent, d, m
WHERE d IS NULL OR d.status='superseded' OR m IS NULL OR
      coalesce(d.chunk_dispatch_epoch,0) <> sent.dispatch OR coalesce(m.approval_epoch,0) <> sent.approval
RETURN sent.id AS doc`, map[string]any{"docs": docs})
	if err != nil {
		slog.WarnContext(ctx, "chunk vectors: could not audit outbound approval", "err", err)
		return nil
	}
	var changed []string
	for _, row := range rows {
		changed = append(changed, getString(row, "doc"))
	}
	return changed
}

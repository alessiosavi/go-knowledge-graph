package graph

import (
	"context"
	"fmt"

	"github.com/neo4j/neo4j-go-driver/v6/neo4j"
)

// txFilterStickyFactRows uses the document index and checks the full tuple.
// The chunk and document are fixed for the batch. Fact rows already carry
// sanitized relation types, just like the audit rows.
func txFilterStickyFactRows(ctx context.Context, tx neo4j.ManagedTransaction, docID, chunkID string, facts []map[string]any) ([]map[string]any, []int, error) {
	rows, err := txRows(ctx, tx, `
MATCH (rf:RejectedFact {doc_id: $doc})
WHERE rf.chunk_id = $cid AND coalesce(rf.judge_verdict, '') <> 'store_floor'
RETURN rf.head_key AS head, rf.rel AS rel, rf.tail_key AS tail`, map[string]any{"doc": docID, "cid": chunkID})
	if err != nil {
		return nil, nil, fmt.Errorf("graph: read sticky rejections: %w", err)
	}
	if len(rows) == 0 {
		return facts, nil, nil
	}
	rejected := make(map[factKey]bool, len(rows))
	for _, row := range rows {
		rejected[factKey{getString(row, "head"), getString(row, "rel"), getString(row, "tail")}] = true
	}
	kept := make([]map[string]any, 0, len(facts))
	var suppressed []int
	for i, f := range facts {
		key := factKey{f["head"].(string), f["rel"].(string), f["tail"].(string)}
		if rejected[key] {
			suppressed = append(suppressed, i)
		} else {
			kept = append(kept, f)
		}
	}
	return kept, suppressed, nil
}

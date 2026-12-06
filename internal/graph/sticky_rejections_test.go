package graph_test

import (
	"context"
	"fmt"
	"os"
	"reflect"
	"slices"
	"testing"

	"github.com/alessiosavi/go-knowledge-graph/internal/graph"
	"github.com/alessiosavi/go-knowledge-graph/internal/graph/graphtest"
)

func TestStickyRejectionFactWrites(t *testing.T) {
	st := graphtest.Store(t)
	for _, tc := range []struct {
		name, verdict string
		otherChunk    bool
		collision     bool
		wantEdges     int64
	}{
		{name: "sticky_same_chunk", verdict: "refuted"},
		{name: "store_floor", verdict: "store_floor", wantEdges: 1},
		{name: "other_chunk", verdict: "refuted", otherChunk: true, wantEdges: 1},
		{name: "colliding_audit_id", verdict: "refuted", collision: true, wantEdges: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			doc, chunk := entitiesTestDoc(t, st, "Dravin coat by Kelmora Atelier.")
			t.Cleanup(func() {
				if err := st.DeleteDocument(context.Background(), doc); err != nil {
					t.Error(err)
				}
			})
			head, tail := "dravin|kelmora", "veylo"
			fact := graph.FactUpsert{HeadKey: head, Rel: "Made By", TailKey: tail, Confidence: 0.9}
			ents := []graph.EntityUpsert{{Key: head, Name: "Dravin coat"}, {Key: tail, Name: "Veylo"}}
			audit := graph.FactAudit{HeadKey: head, Rel: "made_by", TailKey: tail, DocID: doc, ChunkID: chunk, JudgeVerdict: tc.verdict}
			if tc.otherChunk {
				if err := st.PutChunks(ctx, doc, []graph.Chunk{{Seq: 1, Text: "Kelmora Atelier in Veylo."}}); err != nil {
					t.Fatal(err)
				}
				audit.ChunkID = graph.ChunkID(doc, 1)
			}
			if tc.collision {
				audit.HeadKey, audit.Rel, audit.TailKey = "dravin", "kelmora", "made_by|veylo"
				if graph.FactAuditID(head, fact.Rel, tail, chunk) != graph.FactAuditID(audit.HeadKey, audit.Rel, audit.TailKey, chunk) {
					t.Fatal("fixture does not exercise a colliding audit ID")
				}
			}
			if err := st.WriteFactAudit(ctx, audit); err != nil {
				t.Fatal(err)
			}
			// A second occurrence is subject to the same chunk-level rejection.
			otherOccurrence := fact
			otherOccurrence.Confidence = 0.95
			otherOccurrence.HeadMention = graph.Span{Start: 15, End: 30}
			facts := []graph.FactUpsert{fact, otherOccurrence}
			suppressed := []int{-1}
			if err := st.UpsertExtractionOpts(ctx, doc, chunk, "mock:1", ents, facts, graph.WriteOptions{SuppressedFactIndices: &suppressed}); err != nil {
				t.Fatal(err)
			}
			var wantSuppressed []int
			if tc.wantEdges == 0 {
				wantSuppressed = []int{1}
			}
			if !slices.Equal(suppressed, wantSuppressed) {
				t.Errorf("suppressed winning input indices = %v, want %v", suppressed, wantSuppressed)
			}
			query := fmt.Sprintf("MATCH (:Entity)-[r:made_by]->(:Entity) WHERE r.chunk_id = '%s' RETURN count(r) AS n", chunk)
			if got := rawCount(t, os.Getenv(graphtest.URIEnv), query); got != tc.wantEdges {
				t.Errorf("typed edges = %d, want %d", got, tc.wantEdges)
			}
		})
	}
}

func TestStickyRejectionCandidateWrites(t *testing.T) {
	f := newCandidateFixture(t, graphtest.Store(t))
	ctx := t.Context()
	if count := f.count(t, "FactCandidate"); count != 1 {
		t.Fatalf("seeded candidates = %d, want 1", count)
	}
	if err := f.st.WriteFactAudit(ctx, graph.FactAudit{
		HeadKey: f.fact.HeadKey, Rel: f.fact.Rel, TailKey: f.fact.TailKey,
		DocID: f.doc, ChunkID: f.chunk, JudgeVerdict: "refuted",
	}); err != nil {
		t.Fatal(err)
	}
	if applied, err := f.st.PromoteCandidate(ctx, f.id, f.hash, "reviewer"); err != nil || applied {
		t.Errorf("sticky candidate promotion = %v, %v, want false, nil", applied, err)
	}
	uri := os.Getenv(graphtest.URIEnv)
	query := fmt.Sprintf("MATCH (:Entity)-[r]->(:Entity) WHERE r.chunk_id = '%s' RETURN count(r) AS n", f.chunk)
	if count := rawCount(t, uri, query); count != 0 {
		t.Errorf("sticky candidate promotion created %d live edges", count)
	}
	if count := f.count(t, "FactCandidate"); count != 0 {
		t.Errorf("sticky candidate promotion left %d candidates", count)
	}
	f.write(t, true)
	if count := f.count(t, "FactCandidate"); count != 0 {
		t.Errorf("extraction recreated %d sticky candidates", count)
	}
}

func TestStoreFloorCannotOverwriteStickyRejection(t *testing.T) {
	f := newCandidateFixture(t, graphtest.Store(t))
	ctx := t.Context()
	floor := graph.FactAudit{
		HeadKey: f.fact.HeadKey, Rel: f.fact.Rel, TailKey: f.fact.TailKey,
		DocID: f.doc, ChunkID: f.chunk, JudgeVerdict: "store_floor", Reason: "below store_floor", Score: 0.1,
	}
	write := func(a graph.FactAudit) {
		t.Helper()
		if err := f.st.WriteFactAudit(ctx, a); err != nil {
			t.Fatal(err)
		}
	}
	read := func() map[string]any {
		t.Helper()
		query := fmt.Sprintf("MATCH (rf:RejectedFact {id: '%s'}) RETURN properties(rf) AS audit", f.id)
		rows := rawRecords(t, os.Getenv(graphtest.URIEnv), query)
		if len(rows) != 1 {
			t.Fatalf("audits = %d, want 1", len(rows))
		}
		props, _ := rows[0].Get("audit")
		return props.(map[string]any)
	}

	write(floor)
	if got := read()["judge_verdict"]; got != "store_floor" {
		t.Errorf("initial verdict = %v, want store_floor", got)
	}
	audit := floor
	audit.JudgeVerdict, audit.Reason, audit.JudgeModel, audit.Score = "refuted", "source contradicts the relation", "reviewer", 0.9
	write(audit)
	if got := read()["judge_verdict"]; got != audit.JudgeVerdict {
		t.Fatalf("verdict after refutation = %v, want %s", got, audit.JudgeVerdict)
	}
	for _, reason := range []string{audit.Reason, "validity:unsupported relation"} {
		audit.Reason = reason
		write(audit)
		before := read()
		write(floor)
		if after := read(); !reflect.DeepEqual(after, before) {
			t.Errorf("floor overwrote sticky audit: before=%v after=%v", before, after)
		}
	}
}

func TestChunkWritesExpireStickyRejections(t *testing.T) {
	st := graphtest.Store(t)
	ctx := t.Context()
	doc, _ := entitiesTestDoc(t, st, "Dravin coat.")
	t.Cleanup(func() {
		if err := st.DeleteDocument(context.Background(), doc); err != nil {
			t.Error(err)
		}
	})
	chunks := []graph.Chunk{
		{Seq: 0, Text: "Dravin coat.", Hash: "hash-0"},
		{Seq: 1, Text: "Kelmora Atelier.", Hash: "hash-1"},
		{Seq: 2, Text: "Veylo."},
		{Seq: 3, Text: "Dravin coat and Veylo.", Hash: "hash-3"},
		{Seq: 4, Text: "Kelmora Atelier and Veylo.", Hash: "hash-4"},
	}
	if err := st.PutChunks(ctx, doc, chunks); err != nil {
		t.Fatal(err)
	}
	// Seed old live facts before the audits, including a control on a retained chunk.
	head, tail := "kelmora atelier", "veylo"
	fact := graph.FactUpsert{HeadKey: head, Rel: "based_in", TailKey: tail, Confidence: 0.9}
	ents := []graph.EntityUpsert{{Key: head, Name: "Kelmora Atelier"}, {Key: tail, Name: "Veylo"}}
	for _, seq := range []int{1, 4} {
		if err := st.UpsertExtraction(ctx, doc, graph.ChunkID(doc, seq), "mock:1", ents, []graph.FactUpsert{fact}); err != nil {
			t.Fatal(err)
		}
	}
	for _, chunk := range chunks {
		audit := graph.FactAudit{HeadKey: head, Rel: fact.Rel, TailKey: tail, DocID: doc, ChunkID: graph.ChunkID(doc, chunk.Seq), JudgeVerdict: "refuted"}
		if err := st.WriteFactAudit(ctx, audit); err != nil {
			t.Fatal(err)
		}
	}
	checkIDs := func(query string, seqs ...int) {
		t.Helper()
		rows := rawRecords(t, os.Getenv(graphtest.URIEnv), query)
		got := make([]string, 0, len(rows))
		for _, row := range rows {
			id, _ := row.Get("id")
			got = append(got, id.(string))
		}
		want := make([]string, 0, len(seqs))
		for _, seq := range seqs {
			want = append(want, graph.ChunkID(doc, seq))
		}
		if !slices.Equal(got, want) {
			t.Errorf("chunk IDs = %v, want %v (%s)", got, want, query)
		}
	}
	audits := fmt.Sprintf("MATCH (rf:RejectedFact {doc_id: '%s'}) RETURN rf.chunk_id AS id ORDER BY id", doc)
	edges := fmt.Sprintf("MATCH (:Entity)-[r:based_in]->(:Entity) WHERE r.doc_id = '%s' RETURN r.chunk_id AS id ORDER BY id", doc)
	checkIDs(audits, 0, 1, 2, 3, 4)
	checkIDs(edges, 1, 4)

	chunks[0].Text, chunks[0].Hash = "Dravin coat in Veylo.", "new-hash-0"
	chunks[2].Hash = "filled-hash-2"
	chunks[3].Text, chunks[3].Hash = "Dravin coat by Kelmora Atelier.", ""
	if err := st.PutChunks(ctx, doc, chunks[:4]); err != nil {
		t.Fatal(err)
	}
	checkIDs(audits, 1, 2, 4)

	if err := st.DeleteChunksFrom(ctx, doc, 4); err != nil {
		t.Fatal(err)
	}
	checkIDs(audits, 1, 2)
	checkIDs(edges, 1)
}

func TestPutChunksExpiresRejectionsOnRestoredVersion(t *testing.T) {
	st := graphtest.Store(t)
	uri := os.Getenv(graphtest.URIEnv)
	ctx := t.Context()
	source := uniqueSource(t)
	original := testUpsert(t, st, "file", source, "hash-a")
	replacement := testUpsert(t, st, "file", source, "hash-b")
	t.Cleanup(func() {
		for _, id := range []string{original.ID, replacement.ID} {
			if err := st.DeleteDocument(context.Background(), id); err != nil {
				t.Error(err)
			}
		}
	})
	chunks := []graph.Chunk{{Seq: 0, Text: "Dravin coat by Kelmora Atelier.", Hash: "chunk-hash-a"}}
	if err := st.PutChunks(ctx, original.ID, chunks); err != nil {
		t.Fatal(err)
	}
	chunkID := graph.ChunkID(original.ID, 0)
	if err := st.WriteFactAudit(ctx, graph.FactAudit{
		HeadKey: "dravin coat", Rel: "made_by", TailKey: "kelmora atelier",
		DocID: original.ID, ChunkID: chunkID, JudgeVerdict: "refuted",
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.Supersede(ctx, original.ID, replacement.ID); err != nil {
		t.Fatal(err)
	}
	chunkCount := fmt.Sprintf("MATCH (c:Chunk {id: '%s'}) RETURN count(c) AS n", chunkID)
	auditCount := fmt.Sprintf("MATCH (r:RejectedFact {doc_id: '%s', chunk_id: '%s'}) RETURN count(r) AS n", original.ID, chunkID)
	if n := rawCount(t, uri, chunkCount); n != 0 {
		t.Fatalf("superseded chunk count = %d, want 0", n)
	}
	if n := rawCount(t, uri, auditCount); n != 1 {
		t.Fatalf("superseded chunk audit count = %d, want 1", n)
	}
	if restored := testUpsert(t, st, "file", source, "hash-a"); restored.Noop || restored.ID != original.ID {
		t.Fatalf("restore returned %+v, want reprocessing of %s", restored, original.ID)
	}
	if err := st.PutChunks(ctx, original.ID, chunks); err != nil {
		t.Fatal(err)
	}
	if n := rawCount(t, uri, chunkCount); n != 1 {
		t.Errorf("restored chunk count = %d, want 1", n)
	}
	if n := rawCount(t, uri, auditCount); n != 0 {
		t.Errorf("restored chunk audit count = %d, want 0", n)
	}
}

package graph_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/alessiosavi/go-knowledge-graph/internal/domain"
	"github.com/alessiosavi/go-knowledge-graph/internal/graph"
	"github.com/alessiosavi/go-knowledge-graph/internal/graph/graphtest"
)

func hierarchyStore(t *testing.T) *graph.Store {
	t.Helper()
	st := graphtest.Store(t)
	uri := os.Getenv(graphtest.URIEnv)
	rawRun(t, uri, `MERGE (m:GkgMeta {id:'extraction_schema'}) SET m.value=4`)
	t.Cleanup(func() {
		rawRun(t, uri, `MATCH (d:DomainDecision) WHERE d.domain STARTS WITH 't1-graph-' OR d.op_id STARTS WITH 't1-graph-'
OPTIONAL MATCH (o:DomainOp {op_id:d.op_id}) DELETE d,o`)
		rawRun(t, uri, `MATCH (o:DomainOp) WHERE o.op_id STARTS WITH 't1-graph-' DELETE o`)
		rawRun(t, uri, `MATCH (d:Domain) WHERE d.id STARTS WITH 't1-graph-' DETACH DELETE d`)
		rawRun(t, uri, fmt.Sprintf(`MATCH (m:GkgMeta {id:'extraction_schema'}) SET m.value=%d`, graph.ExtractionSchemaVersion))
	})
	return st
}

func TestDomainHierarchyWriteTimeGuard(t *testing.T) {
	st := hierarchyStore(t)
	ctx := t.Context()
	uri := os.Getenv(graphtest.URIEnv)
	rawRun(t, uri, `CREATE (:Domain {id:'t1-graph-flat'}), (:Domain {id:'t1-graph-child'}), (:Domain {id:'t1-graph-parent'})`)
	doc, err := st.UpsertDocument(ctx, graph.DocumentInput{Kind: "text", Source: t.Name(), Hash: "guard", Domain: "t1-graph-flat"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.DeleteDocument(context.Background(), doc.ID) })
	if err := st.SetStatus(ctx, doc.ID, graph.StatusDone, ""); err != nil {
		t.Fatal(err)
	}
	plan := graph.DomainOpPlan{
		Op:     graph.DomainOp{OpID: "t1-graph-late", Action: "move", Docs: []string{doc.ID}, At: time.Now()},
		Target: "t1-graph-late", Targets: map[string]string{doc.ID: "t1-graph-late"},
	}
	if _, err := st.CreateDomainOp(ctx, plan); err != nil {
		t.Fatal(err)
	}
	// Model a slug that was missing in the reservation snapshot and won
	// creation with a link before the first document write.
	rawRun(t, uri, `MATCH (p:Domain {id:'t1-graph-parent'})
CREATE (n:Domain {id:'t1-graph-late'})-[:PART_OF]->(p)`)
	if err := st.MoveDocument(ctx, doc.ID, plan.Target, plan.Op.OpID, "move", "admin"); !errors.Is(err, graph.ErrDomainLinked) {
		t.Errorf("late-target move error=%v", err)
	}
	after, err := st.Document(ctx, doc.ID)
	if err != nil || after.Domain != "t1-graph-flat" || after.Status != graph.StatusDone {
		t.Fatalf("move changed document: %+v %v", after, err)
	}
	if rs, err := st.DomainDecisions(ctx, plan.Op.OpID); err != nil || len(rs) != 0 {
		t.Fatalf("move changed decisions: %+v %v", rs, err)
	}
	if deleted, err := st.DeleteEmptyDomain(ctx, "t1-graph-parent"); deleted || !errors.Is(err, graph.ErrDomainLinked) {
		t.Errorf("linked empty delete=%t %v", deleted, err)
	}
	if deleted, err := st.DeleteEmptyDomain(ctx, "t1-graph-child"); !deleted || err != nil {
		t.Errorf("unlinked empty delete=%t %v", deleted, err)
	}
}

func TestDomainHierarchyTokenCollision(t *testing.T) {
	st := hierarchyStore(t)
	const slug = "t1-graph-collision"
	rawRun(t, os.Getenv(graphtest.URIEnv), fmt.Sprintf(`CREATE (:Domain {id:'t1-graph-existing',tok:'%s'})`, domain.DomainToken(slug)))
	_, err := st.CreateDomain(t.Context(), slug, "", "")
	if !errors.Is(err, graph.ErrInvalidDomainOp) || !strings.Contains(err.Error(), "token collision") {
		t.Fatalf("token collision: %v", err)
	}
	if _, err := st.DomainDocumentIDs(t.Context(), slug); !errors.Is(err, graph.ErrNotFound) {
		t.Fatalf("collision created domain: %v", err)
	}
}

func TestDomainHierarchyParentCapacityRace(t *testing.T) {
	st := hierarchyStore(t)
	other := graphtest.Store(t)
	ctx := t.Context()
	rawRun(t, os.Getenv(graphtest.URIEnv), `CREATE (p:Domain {id:'t1-graph-parent'})
WITH p UNWIND range(1,99) AS n
CREATE (:Domain {id:'t1-graph-child-'+toString(n)})-[:PART_OF]->(p)`)
	start, results := make(chan struct{}), make(chan error, 2)
	for i, store := range []*graph.Store{st, other} {
		go func() {
			<-start
			_, err := store.CreateDomain(ctx, fmt.Sprintf("t1-graph-racer-%d", i), "", "t1-graph-parent")
			results <- err
		}()
	}
	close(start)
	successes := 0
	for range 2 {
		err := <-results
		if err == nil {
			successes++
		} else if !errors.Is(err, graph.ErrInvalidDomainOp) && !graph.IsTransientWriteError(err) {
			t.Errorf("unexpected race error: %v", err)
		}
	}
	if n := rawCount(t, os.Getenv(graphtest.URIEnv), `MATCH (:Domain)-[:PART_OF]->(:Domain {id:'t1-graph-parent'}) RETURN count(*) AS n`); successes != 1 || n != 100 {
		t.Fatalf("successes=%d children=%d", successes, n)
	}
	if _, err := st.CreateDomain(ctx, "t1-graph-overflow", "", "t1-graph-parent"); !errors.Is(err, graph.ErrInvalidDomainOp) {
		t.Fatalf("full parent accepted child: %v", err)
	}
}

func TestDomainHierarchyMergeAdmissionRace(t *testing.T) {
	for _, order := range []string{"link-first", "admission-first", "concurrent"} {
		t.Run(order, func(t *testing.T) {
			st := hierarchyStore(t)
			other := graphtest.Store(t)
			ctx := t.Context()
			rawRun(t, os.Getenv(graphtest.URIEnv), `CREATE (:Domain {id:'t1-graph-parent'}), (:Domain {id:'t1-graph-source'}), (:Domain {id:'t1-graph-target'})`)
			doc, err := st.UpsertDocument(ctx, graph.DocumentInput{Kind: "text", Source: t.Name(), Hash: "merge", Domain: "t1-graph-source"})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = st.DeleteDocument(context.Background(), doc.ID) })
			plan := graph.DomainOpPlan{
				Op:   graph.DomainOp{OpID: "t1-graph-merge", Action: "merge", Docs: []string{doc.ID}, At: time.Now()},
				From: "t1-graph-source", Target: "t1-graph-target", Targets: map[string]string{doc.ID: "t1-graph-target"},
			}
			link := func() error {
				_, err := st.SetDomainParent(ctx, "t1-graph-source", "t1-graph-parent")
				return err
			}
			admit := func() error {
				_, err := other.CreateDomainOp(ctx, plan)
				return err
			}
			var linkErr, admitErr error
			switch order {
			case "link-first":
				linkErr, admitErr = link(), admit()
			case "admission-first":
				admitErr, linkErr = admit(), link()
			case "concurrent":
				start, got := make(chan struct{}), make(chan error, 1)
				go func() { <-start; got <- link() }()
				close(start)
				admitErr, linkErr = admit(), <-got
			}
			switch {
			case linkErr == nil && (errors.Is(admitErr, graph.ErrDomainLinked) || (order == "concurrent" && graph.IsTransientWriteError(admitErr))):
				if _, err := st.DomainOperation(ctx, plan.Op.OpID); !errors.Is(err, graph.ErrNotFound) {
					t.Fatalf("losing admission wrote a reservation: %v", err)
				}
			case admitErr == nil && (errors.Is(linkErr, graph.ErrDomainBusy) || (order == "concurrent" && graph.IsTransientWriteError(linkErr))):
				if n := rawCount(t, os.Getenv(graphtest.URIEnv), `MATCH (:Domain {id:'t1-graph-source'})-[:PART_OF]->(:Domain) RETURN count(*) AS n`); n != 0 {
					t.Fatalf("losing link published %d edges", n)
				}
			default:
				t.Fatalf("link=%v admission=%v, want exactly one winner", linkErr, admitErr)
			}
			after, err := st.Document(ctx, doc.ID)
			if err != nil || after.Domain != "t1-graph-source" || after.Status != graph.StatusReceived {
				t.Fatalf("admission changed document: %+v %v", after, err)
			}
		})
	}
}

func TestDomainHierarchyPendingOperationReferences(t *testing.T) {
	st := hierarchyStore(t)
	ctx := t.Context()
	uri := os.Getenv(graphtest.URIEnv)
	rawRun(t, uri, `CREATE (:Domain {id:'t1-graph-child'}), (:Domain {id:'t1-graph-parent'})`)
	doc, err := st.UpsertDocument(ctx, graph.DocumentInput{Kind: "text", Source: t.Name(), Hash: "op-doc", Domain: "t1-graph-child"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.DeleteDocument(context.Background(), doc.ID) })
	for _, tc := range []struct{ name, reference string }{
		{"from", "from:'t1-graph-child'"},
		{"target", "target:'t1-graph-child'"},
		{"per-document-target", "targets:{d:'t1-graph-child'}"},
		{"member-document", fmt.Sprintf("docs:[%q]", doc.ID)},
		{"decision-domain", ""},
		{"decision-previous", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			props := "op_id:'t1-graph-busy',state:'running'"
			if tc.reference != "" {
				props += "," + tc.reference
			}
			rawRun(t, uri, "CREATE (:DomainOp {"+props+"})")
			t.Cleanup(func() {
				rawRun(t, uri, `MATCH (o:DomainOp {op_id:'t1-graph-busy'})
OPTIONAL MATCH (r:DomainDecision {op_id:o.op_id}) DELETE o,r`)
			})
			switch tc.name {
			case "decision-domain":
				rawRun(t, uri, `CREATE (:DomainDecision {op_id:'t1-graph-busy',domain:'t1-graph-child'})`)
			case "decision-previous":
				rawRun(t, uri, `CREATE (:DomainDecision {op_id:'t1-graph-busy',previous_domain:'t1-graph-child'})`)
			}
			if _, err := st.SetDomainParent(ctx, "t1-graph-child", "t1-graph-parent"); !errors.Is(err, graph.ErrDomainBusy) {
				t.Fatalf("link with referenced child: %v", err)
			}
		})
	}
}

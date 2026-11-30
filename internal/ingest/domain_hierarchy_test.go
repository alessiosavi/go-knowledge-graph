package ingest_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/alessiosavi/go-knowledge-graph/internal/api"
	"github.com/alessiosavi/go-knowledge-graph/internal/graph"
	"github.com/alessiosavi/go-knowledge-graph/internal/graph/graphtest"
	"github.com/alessiosavi/go-knowledge-graph/internal/ingest"
)

func TestDomainHierarchyLinkedRefreshAndDelete(t *testing.T) {
	env := adminEnv(t)
	ctx := t.Context()
	for _, slug := range []string{"t1-refresh-parent", "t1-refresh-child"} {
		if _, err := env.st.CreateDomain(ctx, slug, "", ""); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := env.st.SetDomainParent(ctx, "t1-refresh-child", "t1-refresh-parent"); err != nil {
		t.Fatal(err)
	}
	source := t.Name()
	old := ""
	for i, text := range []string{"Quillon wrote the first notes.", "Zorbo added a second paragraph.", "Acme-Max published the final copy."} {
		slug := "t1-refresh-child"
		if i == 2 {
			slug = ""
		}
		id := mustProcess(t, env, ingest.Input{Kind: "text", Source: source, Text: text, Domain: slug}).DocumentID
		assertAdminDomain(t, env, id, "t1-refresh-child")
		current, err := env.st.Document(ctx, id)
		if err != nil || current.Status != graph.StatusDone {
			t.Fatalf("new version: %+v %v", current, err)
		}
		if old != "" {
			previous, err := env.st.Document(ctx, old)
			if err != nil || previous.Domain != "t1-refresh-child" || previous.Status != graph.StatusSuperseded || old == id {
				t.Fatalf("older version: %+v %v", previous, err)
			}
		}
		old = id
	}
	h := api.NewServer(env.cfg, env.st, env.p).Handler()
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("DELETE", "/v1/documents/"+old, nil))
	if w.Code != http.StatusOK || w.Body.String() != "{\"deleted\":1}\n" {
		t.Fatalf("delete: status=%d body=%s", w.Code, w.Body)
	}
	if _, err := env.st.Document(ctx, old); !errors.Is(err, graph.ErrNotFound) {
		t.Fatalf("deleted version is still present: %v", err)
	}
	domains, err := env.st.ListDomains(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range domains {
		if row.ID == "t1-refresh-child" && row.Parent == "t1-refresh-parent" {
			return
		}
	}
	t.Fatal("deleting the document removed the hierarchy")
}

func TestDomainHierarchyRunningAndResumedMerge(t *testing.T) {
	env := adminEnv(t)
	other := graphtest.Store(t)
	ctx := t.Context()
	a := adminDoc(t, env, "one", "acme-admin")
	b := adminDoc(t, env, "two", "acme-admin")
	adminDoc(t, env, "target", "zorbo-admin")
	if _, err := env.st.CreateDomain(ctx, "t1-merge-parent", "", ""); err != nil {
		t.Fatal(err)
	}
	req := ingest.DomainOpRequest{OpID: "t1-merge-race", Action: "merge", From: "acme-admin", Target: "zorbo-admin"}
	checkRefusedLinks := func() {
		t.Helper()
		snapshot := func() []*graph.Document {
			t.Helper()
			var docs []*graph.Document
			for _, id := range []string{a, b} {
				doc, err := other.Document(ctx, id)
				if err != nil {
					t.Fatal(err)
				}
				docs = append(docs, doc)
			}
			return docs
		}
		before := snapshot()
		records, err := other.DomainDecisions(ctx, req.OpID)
		if err != nil || len(records) != 1 {
			t.Fatalf("merge ledger: %+v %v", records, err)
		}
		for _, slug := range []string{req.From, req.Target} {
			if _, err := other.SetDomainParent(ctx, slug, "t1-merge-parent"); !errors.Is(err, graph.ErrDomainBusy) {
				t.Errorf("link involving %s: %v", slug, err)
			}
		}
		if after := snapshot(); !reflect.DeepEqual(before, after) {
			t.Fatalf("refused links changed documents: before=%+v after=%+v", before, after)
		}
		if after, err := other.DomainDecisions(ctx, req.OpID); err != nil || !reflect.DeepEqual(records, after) {
			t.Fatalf("refused links changed decisions: %+v %v", after, err)
		}
	}
	store := &adminInterceptStore{Store: env.st, afterMove: checkRefusedLinks, failAt: 2}
	ingest.SetDomainOpStore(env.p, store)
	op, err := env.p.RunDomainOp(ctx, req)
	if err == nil || op.State != "failed" {
		t.Fatalf("interrupted merge: %+v %v", op, err)
	}
	checkRefusedLinks()
	resumeChecks := 0
	store.beforeMove = func() error {
		resumeChecks++
		checkRefusedLinks()
		return nil
	}
	op, err = env.p.RunDomainOp(ctx, req)
	if err != nil || op.State != "completed" || resumeChecks != 1 {
		t.Fatalf("resumed merge: %+v %v; checked %d times", op, err, resumeChecks)
	}
	for _, id := range []string{a, b} {
		doc, err := env.st.Document(context.Background(), id)
		if err != nil || doc.Domain != req.Target {
			t.Fatalf("resumed merge document: %+v %v", doc, err)
		}
	}
}

const hierarchyUndoOriginal = "t1-undo-original"

func seedHierarchyUndo(t *testing.T, env pipelineEnv) []string {
	t.Helper()
	uri := os.Getenv(graphtest.URIEnv)
	ids := []string{
		adminDoc(t, env, "undo-a", "zorbo-admin"),
		adminDoc(t, env, "undo-b", "zorbo-admin"),
	}
	slices.Sort(ids)
	rawRecords(t, uri, fmt.Sprintf(`
CREATE (:DomainOp {op_id:'%s',action:'merge',state:'completed',docs:['%s','%s']}),
(:DomainDecision {op_id:'%s',doc_id:'%s',previous_domain:'acme-admin',domain:'zorbo-admin'}),
(:DomainDecision {op_id:'%s',doc_id:'%s',previous_domain:'late-undo-admin',domain:'zorbo-admin'}),
(:Domain {id:'parent-undo-admin',created_by:'admin'})
RETURN 1`, hierarchyUndoOriginal, ids[0], ids[1], hierarchyUndoOriginal, ids[0], hierarchyUndoOriginal, ids[1]))
	t.Cleanup(func() {
		rawRecords(t, uri, `MATCH (r:DomainDecision)
WHERE r.op_id STARTS WITH 't1-undo-original' DELETE r RETURN count(*)`)
	})
	return ids
}

func TestDomainHierarchyUndoLinkWinsBeforeReservation(t *testing.T) {
	env := adminEnv(t)
	other := graphtest.Store(t)
	ctx := t.Context()
	ids := seedHierarchyUndo(t, env)
	for _, slug := range []string{"acme-admin", "late-undo-admin"} {
		if _, err := env.st.CreateDomain(ctx, slug, "", ""); err != nil {
			t.Fatal(err)
		}
	}
	store := &adminInterceptStore{Store: env.st, beforeAdmission: func() {
		if _, err := other.SetDomainParent(ctx, "late-undo-admin", "parent-undo-admin"); err != nil {
			t.Fatalf("link before reservation: %v", err)
		}
	}}
	ingest.SetDomainOpStore(env.p, store)
	_, err := env.p.UndoDomainOp(ctx, hierarchyUndoOriginal)
	if !errors.Is(err, graph.ErrDomainLinked) {
		t.Errorf("undo error = %v, want domain_linked", err)
	}
	undoID := hierarchyUndoOriginal + "-undo"
	if _, err := env.st.DomainOperation(ctx, undoID); !errors.Is(err, graph.ErrNotFound) {
		t.Errorf("undo reservation should be absent, lookup error = %v", err)
	}
	if ledger, err := env.st.DomainDecisions(ctx, undoID); err != nil || len(ledger) != 0 {
		t.Errorf("undo ledger = %+v, error = %v, want no entries", ledger, err)
	}
	for _, id := range ids {
		assertAdminDomain(t, env, id, "zorbo-admin")
	}
}

func TestDomainHierarchyUndoReportsLateLinkedTarget(t *testing.T) {
	env := adminEnv(t)
	ctx := t.Context()
	uri := os.Getenv(graphtest.URIEnv)
	ids := seedHierarchyUndo(t, env)
	store := &adminInterceptStore{Store: env.st, afterMove: func() {
		// Model publication from a snapshot that predates reservation of
		// a per-document destination that did not yet exist.
		rawRecords(t, uri, `MATCH (p:Domain {id:'parent-undo-admin'})
CREATE (:Domain {id:'late-undo-admin',created_by:'admin'})-[:PART_OF]->(p) RETURN p.id`)
	}}
	ingest.SetDomainOpStore(env.p, store)
	h := api.NewServer(env.cfg, env.st, env.p).Handler()
	request := httptest.NewRequest(http.MethodPost, "/v1/admin/domains/undo", strings.NewReader(fmt.Sprintf(`{"op_id":%q}`, hierarchyUndoOriginal)))
	request.RemoteAddr = "127.0.0.1:12345"
	w := httptest.NewRecorder()
	h.ServeHTTP(w, request)
	undoID := hierarchyUndoOriginal + "-undo"
	stored, err := env.st.DomainOperation(ctx, undoID)
	if err != nil || stored.Op.State != "failed" || !slices.Equal(stored.Op.Remaining, ids[1:]) {
		t.Fatalf("saved undo: %+v %v", stored, err)
	}
	if rs, err := env.st.DomainDecisions(ctx, undoID); err != nil || len(rs) != 1 || rs[0].DocID != ids[0] {
		t.Fatalf("undo ledger: %+v %v", rs, err)
	}
	for i, slug := range []string{"acme-admin", "zorbo-admin"} {
		doc, err := env.st.Document(ctx, ids[i])
		if err != nil || doc.Domain != slug {
			t.Fatalf("undo document: %+v %v", doc, err)
		}
	}
	var reply struct {
		Error     string   `json:"error"`
		Detail    string   `json:"detail"`
		OpID      string   `json:"op_id"`
		State     string   `json:"state"`
		Remaining []string `json:"remaining"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &reply); err != nil || w.Code != http.StatusConflict ||
		reply.Error != "domain_linked" || !strings.Contains(reply.Detail, "late-undo-admin") {
		t.Fatalf("undo response: status=%d body=%s error=%v", w.Code, w.Body, err)
	}
	if reply.OpID != undoID || reply.State != stored.Op.State || !slices.Equal(reply.Remaining, stored.Op.Remaining) {
		t.Fatalf("undo response omitted persisted progress: %s", w.Body)
	}
}

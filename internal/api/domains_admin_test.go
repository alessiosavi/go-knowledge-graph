package api_test

import (
	"bytes"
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
	"time"

	"github.com/alessiosavi/go-knowledge-graph/internal/api"
	"github.com/alessiosavi/go-knowledge-graph/internal/config"
	"github.com/alessiosavi/go-knowledge-graph/internal/graph"
	"github.com/alessiosavi/go-knowledge-graph/internal/graph/graphtest"
	"github.com/alessiosavi/go-knowledge-graph/internal/ingest"
	"github.com/neo4j/neo4j-go-driver/v6/neo4j"
)

type domainAdminFake struct {
	op    graph.DomainOp
	err   error
	calls int
}

func (*domainAdminFake) Submit(context.Context, ingest.Input) (ingest.Result, error) {
	return ingest.Result{}, nil
}
func (f *domainAdminFake) RunDomainOp(context.Context, ingest.DomainOpRequest) (graph.DomainOp, error) {
	f.calls++
	if f.op.OpID != "" {
		return f.op, f.err
	}
	return graph.DomainOp{OpID: "acme", State: "running"}, f.err
}
func (f *domainAdminFake) UndoDomainOp(context.Context, string) (graph.DomainOp, error) {
	f.calls++
	if f.op.OpID != "" {
		return f.op, f.err
	}
	return graph.DomainOp{OpID: "undo-acme", State: "completed"}, f.err
}
func TestDomainAdminLoopback(t *testing.T) {
	for _, action := range []string{"move", "merge", "rename", "undo", "create", "parent"} {
		f := &domainAdminFake{}
		h := api.NewServer(config.Config{}, nil, f).Handler()
		r := httptest.NewRequest("POST", "/v1/admin/domains/"+action, bytes.NewBufferString(`{}`))
		r.RemoteAddr = "192.0.2.1:5000"
		r.Header.Set("X-Forwarded-For", "127.0.0.1")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != http.StatusForbidden || f.calls != 0 {
			t.Fatalf("%s code=%d calls=%d", action, w.Code, f.calls)
		}
	}
}
func TestMoveNotDone(t *testing.T) { testDomainAdminError(t, graph.ErrNotDone, 409, "not_done") }
func TestDomainOpsNeedV4(t *testing.T) {
	testDomainAdminError(t, graph.ErrSchemaNotV4, 409, "schema_not_v4")
}
func testDomainAdminError(t *testing.T, err error, status int, code string) {
	t.Helper()
	f := &domainAdminFake{err: err}
	h := api.NewServer(config.Config{}, nil, f).Handler()
	r := httptest.NewRequest("POST", "/v1/admin/domains/move", bytes.NewBufferString(`{"document_ids":["acme"],"domain":"zorbo"}`))
	r.RemoteAddr = "127.0.0.1:5000"
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != status || !bytes.Contains(w.Body.Bytes(), []byte(code)) {
		t.Fatalf("code=%d body=%s", w.Code, w.Body)
	}
}

func TestDomainAdminGraphGuards(t *testing.T) {
	st := graphtest.Store(t)
	p := ingest.NewPipeline(config.Config{}, st, nil, nil, nil)
	h := api.NewServer(config.Config{}, st, p).Handler()
	call := func(action, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("POST", "/v1/admin/domains/"+action, bytes.NewBufferString(body))
		r.RemoteAddr = "[::1]:5000"
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	doc, err := st.UpsertDocument(t.Context(), graph.DocumentInput{Kind: "text", Source: t.Name(), Hash: "quillon"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.DeleteDocument(context.Background(), doc.ID) })
	body := fmt.Sprintf(`{"document_ids":["%s"],"domain":"zorbo","op_id":"api-acme-move"}`, doc.ID)
	adminGraphWrite(t, `MERGE (m:GkgMeta {id:'extraction_schema'}) SET m.value=3`)
	w := call("move", body)
	if w.Code != 409 || !bytes.Contains(w.Body.Bytes(), []byte("schema_not_v4")) {
		t.Fatalf("v3 code=%d body=%s", w.Code, w.Body)
	}
	for _, tc := range []struct{ action, body string }{{"merge", `{"from":"acme","into":"zorbo"}`}, {"rename", `{"domain":"acme","name":"Quillon"}`}, {"create", `{"domain":"acme"}`}, {"parent", `{"domain":"acme","parent":""}`}, {"undo", `{"op_id":"missing"}`}} {
		w = call(tc.action, tc.body)
		if w.Code != 409 || !bytes.Contains(w.Body.Bytes(), []byte("schema_not_v4")) {
			t.Fatalf("v3 %s code=%d body=%s", tc.action, w.Code, w.Body)
		}
	}
	before, err := st.RunReadQuery(t.Context(), `MATCH (o:DomainOp {op_id:'api-acme-move'}) RETURN count(o) AS n`, nil, 0)
	if err != nil || before.Rows[0]["n"] != int64(0) {
		t.Fatalf("v3 wrote operation: %+v err=%v", before, err)
	}
	adminGraphWrite(t, `MATCH (m:GkgMeta {id:'extraction_schema'}) SET m.value=4`)
	t.Cleanup(func() {
		adminGraphWrite(t, fmt.Sprintf(`MATCH (m:GkgMeta {id:'extraction_schema'}) SET m.value=%d`, graph.ExtractionSchemaVersion))
		adminGraphWrite(t, `MATCH (o:DomainOp) WHERE o.op_id STARTS WITH 'api-acme-' DELETE o`)
	})
	w = call("move", body)
	if w.Code != 409 || !bytes.Contains(w.Body.Bytes(), []byte("not_done")) {
		t.Fatalf("busy code=%d body=%s", w.Code, w.Body)
	}
	op, err := st.DomainOperation(t.Context(), "api-acme-move")
	if !errors.Is(err, graph.ErrNotFound) {
		t.Fatalf("busy operation persisted=%+v err=%v", op, err)
	}
	stored, err := st.Document(t.Context(), doc.ID)
	if err != nil || stored.Domain != "" || stored.Status != graph.StatusReceived {
		t.Fatalf("busy move changed document: %+v err=%v", stored, err)
	}
	for _, tc := range []struct {
		action, body string
		status       int
	}{
		{"move", `{"document_ids":["missing"],"domain":"zorbo","op_id":"api-acme-missing"}`, 404},
		{"move", `{"document_ids":["missing"],"domain":"Bad:Slug"}`, 400},
		{"merge", `{"from":"missing","into":"missing-too"}`, 404},
		{"rename", `{"domain":"missing","name":"Quillon"}`, 404},
		{"undo", `{"op_id":"missing"}`, 404},
	} {
		w = call(tc.action, tc.body)
		if w.Code != tc.status {
			t.Fatalf("%s %s code=%d body=%s", tc.action, tc.body, w.Code, w.Body)
		}
	}
}
func adminGraphWrite(t *testing.T, query string) {
	t.Helper()
	ctx := context.Background()
	driver, err := neo4j.NewDriver(os.Getenv(graphtest.URIEnv), neo4j.NoAuth())
	if err != nil {
		t.Fatal(err)
	}
	defer driver.Close(ctx)
	session := driver.NewSession(ctx, neo4j.SessionConfig{AccessMode: neo4j.AccessModeWrite})
	defer session.Close(ctx)
	res, err := session.Run(ctx, query, nil)
	if err == nil {
		_, err = res.Consume(ctx)
	}
	if err != nil {
		t.Fatal(err)
	}
}

func TestDomainAdminProductConflict(t *testing.T) {
	st := graphtest.Store(t)
	ctx := t.Context()
	const src, dst = "api-domguard-source", "api-domguard-target"
	adminGraphWrite(t, fmt.Sprintf(`CREATE (:Domain {id:'%s'}), (:Domain {id:'%s'}), (:ProductStore {store:'api-domguard',domain:'%s'})`, src, dst, src))
	t.Cleanup(func() {
		adminGraphWrite(t, `MATCH (s:ProductStore {store:'api-domguard'}) DELETE s`)
		adminGraphWrite(t, fmt.Sprintf(`MATCH (d:Domain) WHERE d.id IN ['%s','%s'] DELETE d`, src, dst))
		adminGraphWrite(t, `MATCH (o:DomainOp) WHERE o.op_id STARTS WITH 'api-domguard-' DELETE o`)
		adminGraphWrite(t, `MATCH (r:DomainDecision) WHERE r.op_id STARTS WITH 'api-domguard-' DELETE r`)
	})
	doc, err := st.UpsertDocument(ctx, graph.DocumentInput{Kind: "text", Source: t.Name(), Hash: "domguard", Domain: src})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.DeleteDocument(context.Background(), doc.ID) })
	if err := st.SetStatus(ctx, doc.ID, graph.StatusDone, ""); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"api-domguard-resume", "api-domguard-original"} {
		if _, err := st.CreateDomainOp(ctx, graph.DomainOpPlan{
			Op:      graph.DomainOp{OpID: id, Action: "move", Docs: []string{doc.ID}, At: time.Now()},
			Target:  dst,
			Targets: map[string]string{doc.ID: dst},
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.SetDomainOpState(ctx, "api-domguard-original", "completed"); err != nil {
		t.Fatal(err)
	}
	adminGraphWrite(t, fmt.Sprintf(`CREATE (:DomainDecision {op_id:'api-domguard-original',doc_id:'%s',previous_domain:'%s',domain:'%s'})`, doc.ID, src, dst))

	p := ingest.NewPipeline(config.Config{}, st, nil, nil, nil)
	h := api.NewServer(config.Config{}, st, p).Handler()
	for _, tc := range []struct{ name, route, body string }{
		{"move", "move", fmt.Sprintf(`{"document_ids":["%s"],"domain":"%s","op_id":"api-domguard-new"}`, doc.ID, dst)},
		{"resume", "move", fmt.Sprintf(`{"document_ids":["%s"],"domain":"%s","op_id":"api-domguard-resume"}`, doc.ID, dst)},
		{"merge", "merge", fmt.Sprintf(`{"from":"%s","into":"%s","op_id":"api-domguard-merge"}`, src, dst)},
		{"undo", "undo", `{"op_id":"api-domguard-original"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest("POST", "/v1/admin/domains/"+tc.route, bytes.NewBufferString(tc.body))
			r.RemoteAddr = "127.0.0.1:5000"
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			var body map[string]string
			wantDetail := fmt.Sprintf("%s: domain %q is bound to product store %q", graph.ErrDomainHasProducts, src, "api-domguard")
			if w.Code != http.StatusConflict || json.Unmarshal(w.Body.Bytes(), &body) != nil ||
				body["error"] != "domain_has_products" || body["detail"] != wantDetail {
				t.Fatalf("code=%d body=%s", w.Code, w.Body)
			}
		})
	}
}

func TestDomainAdminRenameProductDomain(t *testing.T) {
	st := graphtest.Store(t)
	ctx := t.Context()
	const slug = "api-bound-rename"
	adminGraphWrite(t, `CREATE (:Domain {id:'api-bound-rename',name:'Original',product_guard:17}),
(:ProductStore {store:'api-bound-rename',domain:'api-bound-rename',product_count:1}),
(:Product {id:'api-bound-rename-1',store:'api-bound-rename',domain:'api-bound-rename'})`)
	t.Cleanup(func() {
		adminGraphWrite(t, `MATCH (r:DomainDecision {domain:'api-bound-rename'})
OPTIONAL MATCH (o:DomainOp {op_id:r.op_id}) DELETE r,o`)
		adminGraphWrite(t, `MATCH (n) WHERE ((n:ProductStore OR n:Product) AND n.store='api-bound-rename')
OR (n:Domain AND n.id='api-bound-rename') DELETE n`)
	})
	readProducts := func() []map[string]any {
		result, err := st.RunReadQuery(ctx, `MATCH (s:ProductStore {store:$slug}), (p:Product {store:$slug})
RETURN properties(s) AS binding, properties(p) AS product`, map[string]any{"slug": slug}, 0)
		if err != nil || len(result.Rows) != 1 {
			t.Fatalf("binding and product=%+v error=%v", result, err)
		}
		return result.Rows
	}
	before := readProducts()
	h := api.NewServer(config.Config{}, st, nil).Handler()
	r := httptest.NewRequest("POST", "/v1/admin/domains/rename", bytes.NewBufferString(`{"domain":"api-bound-rename","name":"Changed"}`))
	r.RemoteAddr = "127.0.0.1:5000"
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	var body map[string]string
	if w.Code != http.StatusAccepted || json.Unmarshal(w.Body.Bytes(), &body) != nil ||
		body["state"] != "completed" || body["op_id"] == "" {
		t.Fatalf("code=%d body=%s", w.Code, w.Body)
	}
	result, err := st.RunReadQuery(ctx, `MATCH (d:Domain {id:$slug}) RETURN d.name AS name, d.product_guard AS guard`, map[string]any{"slug": slug}, 0)
	if err != nil || len(result.Rows) != 1 || result.Rows[0]["name"] != "Changed" || result.Rows[0]["guard"] != int64(17) {
		t.Fatalf("renamed domain=%+v error=%v", result, err)
	}
	if after := readProducts(); !reflect.DeepEqual(before, after) {
		t.Fatalf("rename changed binding or product: before=%v after=%v", before, after)
	}
}

func TestDomainAdminProgressResult(t *testing.T) {
	for _, tc := range []struct {
		action    string
		op        graph.DomainOp
		field, id string
	}{
		{"merge", graph.DomainOp{OpID: "acme", State: "incomplete", Remaining: []string{"quillon"}}, "remaining", "quillon"},
		{"undo", graph.DomainOp{OpID: "acme-undo", State: "completed", Skipped: []string{"zorbo"}}, "skipped", "zorbo"},
	} {
		t.Run(tc.action, func(t *testing.T) {
			f := &domainAdminFake{op: tc.op}
			h := api.NewServer(config.Config{}, nil, f).Handler()
			r := httptest.NewRequest("POST", "/v1/admin/domains/"+tc.action, bytes.NewBufferString(`{"op_id":"acme"}`))
			r.RemoteAddr = "127.0.0.1:5000"
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			var result map[string]any
			if w.Code != 202 || json.Unmarshal(w.Body.Bytes(), &result) != nil {
				t.Fatalf("code=%d body=%s", w.Code, w.Body)
			}
			ids, ok := result[tc.field].([]any)
			if result["state"] != tc.op.State || result["op_id"] != tc.op.OpID || !ok || len(ids) != 1 || ids[0] != tc.id {
				t.Fatalf("result=%v", result)
			}
		})
	}
}

func TestDomainAdminConflictProgress(t *testing.T) {
	const legacy = `{"error":"domain_linked","detail":"graph: domain_linked"}` + "\n"
	for _, tc := range []struct {
		name string
		op   graph.DomainOp
		want string
	}{
		{"preflight", graph.DomainOp{OpID: "acme", State: "running", Docs: []string{"first", "last"}}, legacy},
		{"first_write_refused", graph.DomainOp{OpID: "acme", State: "failed", Docs: []string{"first", "last"}, Remaining: []string{"first", "last"}}, legacy},
		{"partial", graph.DomainOp{OpID: "acme", State: "failed", Docs: []string{"first", "last"}, Remaining: []string{"last"}},
			`{"error":"domain_linked","detail":"graph: domain_linked","op_id":"acme","state":"failed","remaining":["last"]}` + "\n"},
	} {
		for _, action := range []string{"move", "merge", "undo"} {
			t.Run(action+"/"+tc.name, func(t *testing.T) {
				f := &domainAdminFake{op: tc.op, err: graph.ErrDomainLinked}
				h := api.NewServer(config.Config{}, nil, f).Handler()
				r := httptest.NewRequest(http.MethodPost, "/v1/admin/domains/"+action, strings.NewReader(`{"op_id":"acme"}`))
				r.RemoteAddr = "127.0.0.1:5000"
				w := httptest.NewRecorder()
				h.ServeHTTP(w, r)
				if w.Code != http.StatusConflict || w.Body.String() != tc.want {
					t.Fatalf("status=%d body=%q, want status=409 body=%q", w.Code, w.Body, tc.want)
				}
			})
		}
	}
}

func hierarchyAdmin(t *testing.T) (*graph.Store, http.Handler, func(string, string, int, string) string) {
	t.Helper()
	st := graphtest.Store(t)
	adminGraphWrite(t, `MERGE (m:GkgMeta {id:'extraction_schema'}) SET m.value=4`)
	t.Cleanup(func() {
		adminGraphWrite(t, `MATCH (d:DomainDecision) WHERE d.domain STARTS WITH 't1-api-' OR d.op_id STARTS WITH 't1-api-'
OPTIONAL MATCH (o:DomainOp {op_id:d.op_id}) DELETE d,o`)
		adminGraphWrite(t, `MATCH (o:DomainOp) WHERE o.op_id STARTS WITH 't1-api-' DELETE o`)
		adminGraphWrite(t, `MATCH (p:ProductStore {store:'t1-api-product'}) DELETE p`)
		adminGraphWrite(t, `MATCH (d:Domain) WHERE d.id STARTS WITH 't1-api-' DETACH DELETE d`)
		adminGraphWrite(t, fmt.Sprintf(`MATCH (m:GkgMeta {id:'extraction_schema'}) SET m.value=%d`, graph.ExtractionSchemaVersion))
	})
	h := api.NewServer(config.Config{}, st, ingest.NewPipeline(config.Config{}, st, nil, nil, nil)).Handler()
	return st, h, func(action, body string, status int, code string) string {
		t.Helper()
		r := httptest.NewRequest("POST", "/v1/admin/domains/"+action, strings.NewReader(body))
		r.RemoteAddr = "[::1]:5000"
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		var response map[string]any
		if w.Code != status || json.Unmarshal(w.Body.Bytes(), &response) != nil || (code != "" && response["error"] != code) {
			t.Fatalf("%s %s: status=%d body=%s, want %d %s", action, body, w.Code, w.Body, status, code)
		}
		if status >= 400 {
			return ""
		}
		id, _ := response["op_id"].(string)
		if id == "" || response["state"] != "completed" {
			t.Fatalf("%s response: %s", action, w.Body)
		}
		if action == "create" {
			var input map[string]string
			if err := json.Unmarshal([]byte(body), &input); err != nil || response["domain"] != input["domain"] {
				t.Fatalf("create response: %s", w.Body)
			}
		}
		return id
	}
}

func hierarchyList(h http.Handler) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", "/v1/domains", nil))
	return w
}

type hierarchyDomain struct {
	graph.DomainCount
	Parent   string   `json:"parent"`
	Children []string `json:"children"`
}

func TestDomainHierarchyAdminJourney(t *testing.T) {
	st, h, call := hierarchyAdmin(t)
	ctx := t.Context()
	list := func() ([]hierarchyDomain, []byte) {
		t.Helper()
		w := hierarchyList(h)
		var rows []hierarchyDomain
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &rows) != nil {
			t.Fatalf("list: status=%d body=%s", w.Code, w.Body)
		}
		return rows, w.Body.Bytes()
	}
	checkAudit := func(id, action, domain, old, note string) {
		t.Helper()
		plan, err := st.DomainOperation(ctx, id)
		if err != nil || plan.Op.Action != action || plan.Op.State != "completed" {
			t.Fatalf("audit operation: %+v %v", plan, err)
		}
		rows, err := st.DomainDecisions(ctx, id)
		if err != nil || len(rows) != 1 {
			t.Fatalf("audit decisions: %+v %v", rows, err)
		}
		r := rows[0]
		if r.DocID != "" || r.Domain != domain || r.PreviousDomain != old || r.Action != action || r.By != "admin" || r.Note != note {
			t.Fatalf("audit decision: %+v", r)
		}
	}
	id := call("create", `{"domain":"t1-api-parent","name":"Parent"}`, 201, "")
	checkAudit(id, "create", "t1-api-parent", "", "Parent")
	call("create", `{"domain":"t1-api-child-a"}`, 201, "")
	call("create", `{"domain":"t1-api-other"}`, 201, "")
	_, flat := list()
	legacy, err := st.RunReadQuery(ctx, `MATCH (d:Domain)
OPTIONAL MATCH (doc:Document {domain:d.id,status:'done'})
WITH d,count(DISTINCT doc) AS documents
OPTIONAL MATCH (p:Product {domain:d.id})
WITH d,documents,count(DISTINCT p) AS products
OPTIONAL MATCH (s:ProductStore {domain:d.id}) WHERE s.domain IS NOT NULL
RETURN d.id AS id,coalesce(d.name,d.id) AS name,documents,products,count(s)>0 AS products_bound
ORDER BY id`, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	type legacyDomain struct {
		ID            string `json:"id"`
		Name          string `json:"name"`
		Documents     int64  `json:"documents"`
		Products      int64  `json:"products"`
		ProductsBound bool   `json:"products_bound"`
	}
	legacyRows := make([]legacyDomain, 0, len(legacy.Rows))
	for _, r := range legacy.Rows {
		legacyRows = append(legacyRows, legacyDomain{r["id"].(string), r["name"].(string), r["documents"].(int64), r["products"].(int64), r["products_bound"].(bool)})
	}
	var legacyWire bytes.Buffer
	if err := json.NewEncoder(&legacyWire).Encode(legacyRows); err != nil || !bytes.Equal(flat, legacyWire.Bytes()) {
		t.Fatalf("flat wire: got %s, want %s, err=%v", flat, &legacyWire, err)
	}
	call("create", `{"domain":"t1-api-parent"}`, 409, "domain_exists")
	call("create", `{"domain":"d-0123abcd"}`, 400, "invalid_domain_op")
	call("create", `{"domain":"t1-api-missing-parent","parent":"t1-api-unknown"}`, 404, "not_found")
	call("create", `{"domain":"t1-api-self","parent":"t1-api-self"}`, 400, "invalid_domain_op")
	call("parent", `{"domain":"t1-api-unknown","parent":"t1-api-parent"}`, 404, "not_found")
	call("parent", `{"domain":"t1-api-child-a","parent":"t1-api-unknown"}`, 404, "not_found")
	call("parent", `{"domain":"t1-api-child-a","parent":"t1-api-child-a"}`, 400, "invalid_domain_op")
	call("parent", `{"domain":"t1-api-child-a"}`, 400, "invalid_domain_op")
	id = call("parent", `{"domain":"t1-api-child-a","parent":""}`, 200, "")
	checkAudit(id, "parent", "t1-api-child-a", "", "")
	if _, got := list(); !bytes.Equal(flat, got) {
		t.Fatalf("clear of unlinked domain changed response bytes: %s", got)
	}
	call("create", `{"domain":"t1-api-child-z","parent":"t1-api-parent"}`, 201, "")
	id = call("parent", `{"domain":"t1-api-child-a","parent":"t1-api-parent"}`, 200, "")
	checkAudit(id, "parent", "t1-api-child-a", "", "t1-api-parent")
	call("parent", `{"domain":"t1-api-parent","parent":"t1-api-other"}`, 400, "invalid_domain_op")
	call("parent", `{"domain":"t1-api-other","parent":"t1-api-child-a"}`, 400, "invalid_domain_op")
	call("create", `{"domain":"t1-api-grandchild","parent":"t1-api-child-a"}`, 400, "invalid_domain_op")
	linked, _ := list()
	byID := map[string]hierarchyDomain{}
	for _, row := range linked {
		byID[row.ID] = row
	}
	if !slices.Equal(byID["t1-api-parent"].Children, []string{"t1-api-child-a", "t1-api-child-z"}) ||
		byID["t1-api-child-a"].Parent != "t1-api-parent" || byID["t1-api-child-a"].Name != "t1-api-child-a" {
		t.Fatalf("linked listing: %+v", byID)
	}
	call("rename", `{"domain":"t1-api-parent","name":"Renamed Parent"}`, 202, "")
	call("rename", `{"domain":"t1-api-child-a","name":"Renamed Child"}`, 202, "")
	id = call("parent", `{"domain":"t1-api-child-a","parent":"t1-api-other"}`, 200, "")
	checkAudit(id, "parent", "t1-api-child-a", "t1-api-parent", "t1-api-other")
	id = call("parent", `{"domain":"t1-api-child-a","parent":""}`, 200, "")
	checkAudit(id, "parent", "t1-api-child-a", "t1-api-other", "")
}

func TestDomainHierarchyAdminBusyAndProducts(t *testing.T) {
	st, h, call := hierarchyAdmin(t)
	ctx := t.Context()
	call("create", `{"domain":"t1-api-parent"}`, 201, "")
	call("create", `{"domain":"t1-api-child","parent":"t1-api-parent"}`, 201, "")
	adminGraphWrite(t, `CREATE (:DomainOp {op_id:'t1-api-stranded',state:'running',target:'t1-api-parent',targets:{doc:'t1-api-held'}})`)
	w := hierarchyList(h)
	if w.Code != 200 {
		t.Fatalf("list: status=%d body=%s", w.Code, w.Body)
	}
	countOps := func() any {
		t.Helper()
		result, err := st.RunReadQuery(ctx, `MATCH (o:DomainOp) RETURN count(o) AS n`, nil, 0)
		if err != nil || len(result.Rows) != 1 {
			t.Fatalf("operation count: %+v %v", result, err)
		}
		return result.Rows[0]["n"]
	}
	ops := countOps()
	audit, err := st.DomainDecisions(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	call("create", `{"domain":"t1-api-held"}`, 409, "domain_busy")
	call("create", `{"domain":"t1-api-aborted","parent":"t1-api-parent"}`, 409, "domain_busy")
	if after := hierarchyList(h); after.Code != 200 || after.Body.String() != w.Body.String() {
		t.Fatalf("failed create changed domain listing: %s", after.Body)
	}
	if after, err := st.DomainDecisions(ctx, ""); err != nil || !reflect.DeepEqual(audit, after) {
		t.Fatalf("failed create changed audit: %v", err)
	}
	if after := countOps(); after != ops {
		t.Fatalf("failed create changed operation count: %v to %v", ops, after)
	}
	// Clearing must work even when the child itself is busy.
	adminGraphWrite(t, `MATCH (o:DomainOp {op_id:'t1-api-stranded'}) SET o.from='t1-api-child',o.state='failed'`)
	call("parent", `{"domain":"t1-api-child","parent":""}`, 200, "")
	call("parent", `{"domain":"t1-api-child","parent":"t1-api-parent"}`, 409, "domain_busy")
	adminGraphWrite(t, `MATCH (o:DomainOp {op_id:'t1-api-stranded'}) DELETE o`)
	call("parent", `{"domain":"t1-api-child","parent":"t1-api-parent"}`, 200, "")
	adminGraphWrite(t, `CREATE (:ProductStore {store:'t1-api-product',domain:'t1-api-child'})`)
	w = hierarchyList(h)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"products_bound":true,"parent":"t1-api-parent"`) {
		t.Fatalf("legacy bound child: %s", w.Body)
	}
	call("parent", `{"domain":"t1-api-child","parent":""}`, 200, "")
	call("parent", `{"domain":"t1-api-child","parent":"t1-api-parent"}`, 409, "domain_has_products")
	call("create", `{"domain":"t1-api-aborted","parent":"t1-api-child"}`, 409, "domain_has_products")
}

func TestDomainHierarchyMutationMatrix(t *testing.T) {
	st, _, call := hierarchyAdmin(t)
	ctx := t.Context()
	for _, slug := range []string{"parent", "child", "flat"} {
		call("create", fmt.Sprintf(`{"domain":"t1-api-%s"}`, slug), 201, "")
	}
	call("parent", `{"domain":"t1-api-child","parent":"t1-api-parent"}`, 200, "")
	docs := map[string]string{}
	for _, slug := range []string{"parent", "child", "flat"} {
		doc, err := st.UpsertDocument(ctx, graph.DocumentInput{Kind: "text", Source: t.Name() + slug, Hash: "matrix", Domain: "t1-api-" + slug})
		if err != nil {
			t.Fatal(err)
		}
		docs[slug] = doc.ID
		t.Cleanup(func() { _ = st.DeleteDocument(context.Background(), doc.ID) })
		if err := st.SetStatus(ctx, doc.ID, graph.StatusDone, ""); err != nil {
			t.Fatal(err)
		}
	}
	before, err := st.DomainDecisions(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, slug := range []string{"parent", "child"} {
		t.Run(slug, func(t *testing.T) {
			for _, tc := range []struct{ action, from, target string }{
				{"move", slug, "flat"}, {"move", "flat", slug},
				{"merge", slug, "flat"}, {"merge", "flat", slug},
			} {
				opID := "t1-api-" + tc.action + "-" + tc.from + "-" + tc.target
				var body string
				if tc.action == "move" {
					body = fmt.Sprintf(`{"document_ids":[%q],"domain":"t1-api-%s","op_id":%q}`, docs[tc.from], tc.target, opID)
				} else {
					body = fmt.Sprintf(`{"from":"t1-api-%s","into":"t1-api-%s","op_id":%q}`, tc.from, tc.target, opID)
				}
				call(tc.action, body, 409, "domain_linked")
				if _, err := st.DomainOperation(ctx, opID); !errors.Is(err, graph.ErrNotFound) {
					t.Fatalf("refused %s persisted: %v", opID, err)
				}
			}
			for _, tc := range []struct{ from, target string }{{slug, "flat"}, {"flat", slug}} {
				opID := "t1-api-original-" + tc.from + "-" + tc.target
				adminGraphWrite(t, fmt.Sprintf(`CREATE (:DomainOp {op_id:'%s',action:'move',state:'completed',docs:['%s']}),
(:DomainDecision {op_id:'%s',doc_id:'%s',previous_domain:'t1-api-%s',domain:'t1-api-%s'})`,
					opID, docs[tc.target], opID, docs[tc.target], tc.from, tc.target))
				call("undo", fmt.Sprintf(`{"op_id":%q}`, opID), 409, "domain_linked")
				if _, err := st.DomainOperation(ctx, opID+"-undo"); !errors.Is(err, graph.ErrNotFound) {
					t.Fatalf("refused undo persisted: %v", err)
				}
				adminGraphWrite(t, fmt.Sprintf(`MATCH (o:DomainOp {op_id:'%s'}), (d:DomainDecision {op_id:'%s'}) DELETE o,d`, opID, opID))
			}
		})
	}
	for slug, id := range docs {
		doc, err := st.Document(ctx, id)
		if err != nil || doc.Domain != "t1-api-"+slug || doc.Status != graph.StatusDone {
			t.Fatalf("%s changed: %+v %v", slug, doc, err)
		}
	}
	if after, err := st.DomainDecisions(ctx, ""); err != nil || !reflect.DeepEqual(before, after) {
		t.Fatalf("refused mutations changed decisions: %+v %v", after, err)
	}
}

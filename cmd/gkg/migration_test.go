package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/alessiosavi/go-knowledge-graph/internal/config"
	"github.com/alessiosavi/go-knowledge-graph/internal/graph"
	"github.com/alessiosavi/go-knowledge-graph/internal/graph/graphtest"
	"github.com/alessiosavi/go-knowledge-graph/internal/ingest"
	"github.com/alessiosavi/go-knowledge-graph/internal/textclean"
	"github.com/neo4j/neo4j-go-driver/v6/neo4j"
)

func TestCommandsRefuseNewerSchema(t *testing.T) {
	for _, args := range [][]string{{"migrate"}, {"ingest", "x.txt"}, {"mcp"}, {"serve"}, {"repair-names"}} {
		t.Run(args[0], func(t *testing.T) {
			_, _, _ = migrationCommandFixture(t)
			newer := graph.ExtractionSchemaVersion + 1
			migrationQuery(t, `CREATE (:GkgMeta {id: 'extraction_schema', value: $version})`, map[string]any{"version": newer})
			if args[0] == "repair-names" {
				migrationQuery(t, `CREATE (:Entity {id: 'repair-newer', key: 'quillon', name: '(Quillon)'})`, nil)
				t.Cleanup(func() {
					migrationQuery(t, `MATCH (e:Entity {id: 'repair-newer'}) DELETE e`, nil)
				})
			}
			// Keep an accidental serve startup bounded; it must report the
			// schema error before attempting to bind this occupied address.
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer ln.Close()
			t.Setenv("GKG_SERVER_ADDR", ln.Addr().String())
			t.Setenv("GKG_MEMGRAPH_URI", os.Getenv(graphtest.URIEnv))
			// An accidental MCP startup must also return instead of waiting
			// for the test runner's stdin. No MCP transport should be opened.
			stdin, err := os.Open(os.DevNull)
			if err != nil {
				t.Fatal(err)
			}
			defer stdin.Close()
			previousStdin := os.Stdin
			os.Stdin = stdin
			defer func() { os.Stdin = previousStdin }()
			before := graphtest.Snapshot(t)
			var out, errb bytes.Buffer
			code := run(args, &out, &errb)
			want := fmt.Sprintf("gkg %s: graph extraction schema v%d is newer than this binary (v%d); deploy a newer gkg or restore the pre-migration snapshot\n", args[0], newer, graph.ExtractionSchemaVersion)
			if code != 1 || errb.String() != want || out.Len() != 0 {
				t.Errorf("run(%v) = %d, stdout %q, stderr %q; want exit 1, empty stdout and %q", args, code, &out, &errb, want)
			}
			before.AssertUnchanged(t, args[0])
		})
	}
}

func TestBuildPipelineWriteModeV3(t *testing.T) {
	st := graphtest.MigrationStore(t)
	migrationQuery(t, `MATCH (m:GkgMeta {id:'extraction_schema'}) SET m.value=3`, nil)
	if v, err := st.SchemaVersion(context.Background()); err != nil || v >= graph.SchemaVersionV4 {
		t.Fatalf("precondition: schema marker = %d (%v); want below %d", v, err, graph.SchemaVersionV4)
	}
	for _, confirmation := range []bool{false, true} {
		cfg := config.Config{
			Extractor: config.ExtractorConfig{Mode: "mock"},
			Facts:     config.FactsConfig{RequireConfirmation: confirmation},
		}
		pipe, _, err := buildPipeline(context.Background(), cfg, st)
		if err != nil {
			t.Fatal(err)
		}
		if mode := pipe.WriteMode(); mode != (ingest.WriteMode{}) {
			t.Errorf("v3 WriteMode (require_confirmation=%v) = %+v; want zero value", confirmation, mode)
		}
	}
}

func TestBuildPipelineWriteModeV4(t *testing.T) {
	st := graphtest.MigrationStore(t)
	// A current marker activates every v4 write mode at the CLI boundary.
	migrationQuery(t, `MATCH (m:GkgMeta {id: 'extraction_schema'}) SET m.value = $version`, map[string]any{"version": graph.SchemaVersionV4})
	for _, confirmation := range []bool{false, true} {
		cfg := config.Config{
			Extractor: config.ExtractorConfig{Mode: "mock"},
			Facts:     config.FactsConfig{RequireConfirmation: confirmation},
		}
		pipe, _, err := buildPipeline(context.Background(), cfg, st)
		if err != nil {
			t.Fatal(err)
		}
		want := ingest.WriteMode{Hygiene: true, Domains: true, RequireConfirmation: confirmation}
		if mode := pipe.WriteMode(); mode != want {
			t.Errorf("v4 WriteMode = %+v; want %+v", mode, want)
		}
	}
}

func TestIngestRejectsOutdatedExtractionSchema(t *testing.T) {
	st, id, _ := migrationCommandFixture(t)
	ctx := context.Background()
	for _, marker := range []string{"missing", "old"} {
		t.Run(marker, func(t *testing.T) {
			migrationQuery(t, `MATCH (m:GkgMeta {id: 'extraction_schema'}) DELETE m`, nil)
			if marker == "old" {
				migrationQuery(t, `CREATE (:GkgMeta {id: 'extraction_schema', value: 1})`, nil)
			}
			queries := []string{
				`MATCH (n) RETURN labels(n), properties(n) ORDER BY id(n)`,
				`MATCH (a)-[r]->(b) RETURN id(a), type(r), properties(r), id(b) ORDER BY id(r)`,
			}
			before := make([][]*neo4j.Record, len(queries))
			for i, query := range queries {
				before[i] = migrationQuery(t, query, nil)
			}
			var out, errb bytes.Buffer
			code := run([]string{"ingest", "unused.md"}, &out, &errb)
			want := "gkg ingest: graph extraction schema is outdated; run \"gkg migrate\" (re-extracts all documents) or start \"gkg serve\" first\n"
			if code != 1 || errb.String() != want || out.Len() != 0 {
				t.Fatalf("ingest = %d, stdout %q, stderr %q; want exit 1 and %q", code, &out, &errb, want)
			}
			for i, query := range queries {
				if after := migrationQuery(t, query, nil); !reflect.DeepEqual(before[i], after) {
					t.Errorf("ingest modified store: %s", query)
				}
			}
			doc, err := st.Document(ctx, id)
			if err != nil || doc.Status != graph.StatusDone {
				t.Errorf("legacy document = %+v, %v; want done", doc, err)
			}
		})
	}
}

func TestMigrateReextractsOutdatedGraph(t *testing.T) {
	st, id, name := migrationCommandFixture(t)
	// A pre-existing in-flight document must also be processed, even though
	// it is not one of the terminal documents the migration requeues.
	otherID, otherName := migrationCommandDocument(t, st, graph.StatusChunked)
	var out, errb bytes.Buffer
	if code := run([]string{"migrate"}, &out, &errb); code != 0 || errb.Len() != 0 {
		t.Fatalf("migrate = %d, stdout %q, stderr %q", code, &out, &errb)
	}
	if out.String() != "schema ok\nre-extraction: processed=2 failed=0\n" {
		t.Errorf("migrate stdout = %q", &out)
	}
	for docID, entityName := range map[string]string{id: name, otherID: otherName} {
		assertMigratedCommandDocument(t, st, docID, entityName)
	}
	if current, err := st.ExtractionSchemaCurrent(context.Background()); err != nil || !current {
		t.Errorf("schema current = %v, %v; want true, nil", current, err)
	}
}

func TestMigrateWithoutExtractorLeavesRecoveryQueued(t *testing.T) {
	st, id, name := migrationCommandFixture(t)
	t.Setenv("GKG_EXTRACTOR_MODE", "")
	var out, errb bytes.Buffer
	if code := run([]string{"migrate"}, &out, &errb); code != 1 {
		t.Fatalf("migrate = %d, stdout %q, stderr %q; want exit 1", code, &out, &errb)
	}
	if out.String() != "schema ok\n" || !strings.Contains(errb.String(), "unknown provider") || !strings.Contains(errb.String(), `start "gkg serve" with a usable extractor to finish the re-extraction`) {
		t.Fatalf("missing extractor: stdout %q, stderr %q", &out, &errb)
	}
	assertCommandRecoveryQueued(t, st, id)
	// A later run must recover the work even though the schema marker is
	// already current after the first run's successful destructive upgrade.
	t.Setenv("GKG_EXTRACTOR_MODE", "mock")
	out.Reset()
	errb.Reset()
	if code := run([]string{"migrate"}, &out, &errb); code != 0 {
		t.Fatalf("retry migrate = %d, stdout %q, stderr %q", code, &out, &errb)
	}
	assertMigratedCommandDocument(t, st, id, name)
}

func TestMigrateExtractorFailureKeepsRecoveryQueued(t *testing.T) {
	st, id, name := migrationCommandFixture(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "extractor unavailable", http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	t.Setenv("GKG_EXTRACTOR_MODE", "sidecar")
	t.Setenv("GKG_EXTRACTOR_SIDECAR_URL", srv.URL)
	// Also exercise a received submission: Process persists its chunks and
	// drops the spool before the unavailable extractor causes a failure.
	cfg, err := loadConfig()
	if err != nil {
		t.Fatal(err)
	}
	pipe, _, err := buildPipeline(context.Background(), cfg, st)
	if err != nil {
		t.Fatal(err)
	}
	queuedName := name + "Queued"
	queued, err := pipe.Submit(context.Background(), ingest.Input{Kind: "text", Text: queuedName + " wrote another note.", Source: queuedName})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := st.DeleteDocument(context.Background(), queued.DocumentID); err != nil {
			t.Error(err)
		}
	})
	var out, errb bytes.Buffer
	if code := run([]string{"migrate"}, &out, &errb); code != 1 {
		t.Fatalf("migrate = %d, stdout %q, stderr %q; want exit 1", code, &out, &errb)
	}
	if out.String() != "schema ok\nre-extraction: processed=0 failed=2\n" || !strings.Contains(errb.String(), "extractor unavailable") || !strings.Contains(errb.String(), `start "gkg serve" with a usable extractor to finish the re-extraction`) {
		t.Fatalf("failed extractor: stdout %q, stderr %q", &out, &errb)
	}
	assertCommandRecoveryQueued(t, st, id, queued.DocumentID)
	t.Setenv("GKG_EXTRACTOR_MODE", "mock")
	out.Reset()
	errb.Reset()
	if code := run([]string{"migrate"}, &out, &errb); code != 0 {
		t.Fatalf("retry migrate = %d, stdout %q, stderr %q", code, &out, &errb)
	}
	assertMigratedCommandDocument(t, st, id, name)
	assertMigratedCommandDocument(t, st, queued.DocumentID, queuedName)
}

func migrationCommandStore(t *testing.T) *graph.Store {
	t.Helper()
	st := graphtest.MigrationStore(t)
	t.Chdir(t.TempDir())
	for key, value := range map[string]string{
		"GKG_CONFIG": "", "GKG_MEMGRAPH_URI": os.Getenv(graphtest.URIEnv),
		"GKG_MEMGRAPH_USER": "", "GKG_MEMGRAPH_PASSWORD": "",
		"GKG_EXTRACTOR_MODE": "mock", "GKG_CONVERTER_MODE": "off",
		"GKG_EMBEDDER_ENABLED": "false", "GKG_JUDGE_MODE": "off",
		"GKG_INGEST_SPOOL_DIR": t.TempDir(),
		"GKG_DOMAIN_SEED_FILE": "detect-all",
	} {
		t.Setenv(key, value)
	}
	return st
}

func migrationCommandFixture(t *testing.T) (*graph.Store, string, string) {
	t.Helper()
	st := migrationCommandStore(t)
	// Isolate foreign fixtures from this command's global recovery set;
	// MigrationStore restores their statuses, errors and timestamps.
	migrationQuery(t, `MATCH (d:Document) SET d.status = 'failed'`, nil)
	id, name := migrationCommandDocument(t, st, graph.StatusDone)
	migrationQuery(t, `CREATE (:Entity {key: $key}), (:RejectedFact {doc_id: $doc})`, map[string]any{"key": "person:" + graph.EntityKey(name), "doc": id})
	t.Cleanup(func() {
		migrationQuery(t, `MATCH (r:RejectedFact {doc_id: $doc}) DETACH DELETE r`, map[string]any{"doc": id})
	})
	migrationQuery(t, `MATCH (m:GkgMeta {id: 'extraction_schema'}) DELETE m`, nil)
	return st, id, name
}

func migrationCommandDocument(t *testing.T, st *graph.Store, status graph.Status) (string, string) {
	t.Helper()
	ctx := context.Background()
	name := fmt.Sprintf("CliMigration%d", time.Now().UnixNano())
	text := name + " wrote a stored note."
	res, err := st.UpsertDocument(ctx, graph.DocumentInput{Kind: "text", Source: name, Hash: "stored"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := st.DeleteDocument(ctx, res.ID); err != nil {
			t.Error(err)
		}
	})
	if err := st.PutChunks(ctx, res.ID, []graph.Chunk{{Text: text, End: len(text)}}); err != nil {
		t.Fatal(err)
	}
	if err := st.SetStatus(ctx, res.ID, status, ""); err != nil {
		t.Fatal(err)
	}
	return res.ID, name
}

func assertMigratedCommandDocument(t *testing.T, st *graph.Store, id, name string) {
	t.Helper()
	ctx := context.Background()
	doc, err := st.Document(ctx, id)
	if err != nil || doc.Status != graph.StatusDone {
		t.Fatalf("migrated document = %+v, %v; want done", doc, err)
	}
	key := "@" + doc.Domain + ":" + graph.EntityKey(name)
	view, err := st.EntityView(ctx, key, false)
	if err != nil || view.Key != key || len(view.Facts) != 1 {
		t.Errorf("domain-scoped entity = %+v, %v; want one fact", view, err)
	}
	rows := migrationQuery(t, `MATCH (e:Entity {key: $key}) RETURN e.key`, map[string]any{"key": "person:" + graph.EntityKey(name)})
	if len(rows) != 0 {
		t.Error("typed legacy entity survived")
	}
}

func assertCommandRecoveryQueued(t *testing.T, st *graph.Store, ids ...string) {
	t.Helper()
	docs, err := st.InFlight(context.Background())
	if err != nil || len(docs) != len(ids) {
		t.Fatalf("recovery documents = %+v, %v; want %d queued fixtures", docs, err, len(ids))
	}
	queued := make(map[string]graph.Status)
	for _, doc := range docs {
		queued[doc.ID] = doc.Status
	}
	for _, id := range ids {
		if queued[id] != graph.StatusChunked {
			t.Errorf("recovery document %s status = %s; want chunked", id, queued[id])
		}
	}
	if rows := migrationQuery(t, `MATCH (e:Entity) RETURN e.key LIMIT 1`, nil); len(rows) != 0 {
		t.Error("migration did not clear legacy entities before extractor failure")
	}
}

func migrationQuery(t *testing.T, query string, params map[string]any) []*neo4j.Record {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	drv, err := neo4j.NewDriver(os.Getenv(graphtest.URIEnv), neo4j.NoAuth())
	if err != nil {
		t.Fatal(err)
	}
	defer drv.Close(ctx)
	sess := drv.NewSession(ctx, neo4j.SessionConfig{AccessMode: neo4j.AccessModeWrite})
	defer sess.Close(ctx)
	res, err := sess.Run(ctx, query, params)
	if err != nil {
		t.Fatal(err)
	}
	rows, err := res.Collect(ctx)
	if err != nil {
		t.Fatal(err)
	}
	return rows
}

func TestIngestProductFlagsPersistAndClear(t *testing.T) {
	st := migrationCommandStore(t)
	const source = "cli-refs-test"
	const store = "cli-refs.test"
	migrationQuery(t, `
CREATE (:Domain {id:'cli-refs'}), (:ProductStore {store:$store,domain:'cli-refs'})`, map[string]any{"store": store})
	t.Cleanup(func() {
		for _, q := range []string{
			`MATCH (d:Document {source:'cli-refs-test'}) DETACH DELETE d`,
			`MATCH (r:ProductRef {store:$store}) DETACH DELETE r`,
			`MATCH (s:ProductStore {store:$store}) DELETE s`,
			`MATCH (d:Domain {id:'cli-refs'}) DELETE d`,
		} {
			migrationQuery(t, q, map[string]any{"store": store})
		}
	})
	for _, test := range []struct {
		input string
		flags []string
		want  []string
	}{
		{"First test page.", []string{"--product", store + ":2", "--product", store + ":1"}, []string{store + ":1", store + ":2"}},
		{"Second test page inherits.", nil, []string{store + ":1", store + ":2"}},
		{"Third test page clears.", []string{"--clear-products"}, []string{}},
	} {
		if err := os.WriteFile("page.txt", []byte(test.input), 0o600); err != nil {
			t.Fatal(err)
		}
		var out, errb bytes.Buffer
		args := append([]string{"ingest", "--source", source}, test.flags...)
		args = append(args, "page.txt")
		if code := run(args, &out, &errb); code != 0 {
			t.Fatalf("ingest %v: exit=%d, stderr=%s", args, code, errb.String())
		}
		id, _, _ := strings.Cut(strings.TrimPrefix(out.String(), "document_id="), " ")
		doc, err := st.Document(t.Context(), id)
		if err != nil {
			t.Fatal(err)
		}
		if doc.Status != graph.StatusDone || !reflect.DeepEqual(doc.ProductRefs, test.want) {
			t.Errorf("ingest %v: status=%s refs=%#v, want done and %#v", args, doc.Status, doc.ProductRefs, test.want)
		}
		if doc.Domain != "cli-refs" {
			t.Errorf("ingest %v: domain=%q, want cli-refs", args, doc.Domain)
		}
	}
}

func TestIngestContentDuplicateOutputAndForce(t *testing.T) {
	st := migrationCommandStore(t)
	ctx := t.Context()
	const (
		domain = "cli-content-dedup"
		store  = "cli-dedup.test"
		ref    = store + ":1"
		source = "stored.pdf"
		file   = "renamed.pdf"
	)
	migrationQuery(t, `CREATE (:Domain {id:$domain}), (:ProductStore {store:$store,domain:$domain})`,
		map[string]any{"domain": domain, "store": store})
	t.Cleanup(func() {
		migrationQuery(t, `MATCH (d:Document) WHERE d.source IN [$target, $file] DETACH DELETE d`,
			map[string]any{"target": source, "file": file})
		migrationQuery(t, `MATCH (r:ProductRef {store:$store}) DETACH DELETE r`, map[string]any{"store": store})
		migrationQuery(t, `MATCH (s:ProductStore {store:$store}), (d:Domain {id:$domain}) DELETE s, d`,
			map[string]any{"store": store, "domain": domain})
	})
	// It has PDF magic but fails the native envelope check if the CLI
	// decodes it. Seed the decoder key to exercise both the shortcut and force.
	body := []byte("%PDF-1.4 seeded content")
	keyInput := append(fmt.Appendf(nil, "native-pdf \"application/pdf\" \".pdf\"\x00%d\x00", textclean.Version), body...)
	target, err := st.UpsertDocument(ctx, graph.DocumentInput{
		Kind: "file", Source: source, Hash: "stored", Domain: domain,
		DecoderInputSHA256: fmt.Sprintf("%x", sha256.Sum256(keyInput)), ProductRefs: []string{store + ":2", store + ":3"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SetStatus(ctx, target.ID, graph.StatusDone, ""); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, body, 0o600); err != nil {
		t.Fatal(err)
	}
	prefix := fmt.Sprintf("document_id=%s status=done noop=true duplicate_of=%s (%s)", target.ID, source, target.ID)
	for _, tc := range []struct {
		name  string
		flags []string
		want  string
	}{
		{"missing refs", []string{"-product", ref}, prefix + " products_not_applied=" + ref + "\n"},
		{"subset of refs", []string{"-product", store + ":2"}, prefix + " products_not_applied=\n"},
		{"same refs", []string{"-product", store + ":2", "-product", store + ":3"}, prefix + "\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out, errb bytes.Buffer
			args := append(append([]string{"ingest"}, tc.flags...), file)
			if code := run(args, &out, &errb); code != 0 || out.String() != tc.want {
				t.Fatalf("ingest: exit=%d, stdout=%q, stderr=%q, want %q", code, &out, &errb, tc.want)
			}
		})
	}
	var out, errb bytes.Buffer
	if code := run([]string{"ingest", "-force", "-product", ref, file}, &out, &errb); code != 1 ||
		!strings.Contains(errb.String(), "startxref") || out.Len() != 0 {
		t.Fatalf("forced ingest: exit=%d, stdout=%q, stderr=%q, want decoder rejection", code, &out, &errb)
	}
	t.Run("control characters", func(t *testing.T) {
		rawID := target.ID + "\x1b[0m"
		rawRef := ref + "\n\x1b[7m"
		t.Cleanup(func() {
			migrationQuery(t, `MATCH (d:Document {id:$raw_id}) SET d.id=$id, d.source=$source`,
				map[string]any{"raw_id": rawID, "id": target.ID, "source": source})
		})
		migrationQuery(t, `MATCH (d:Document {id:$id}) SET d.id=$raw_id, d.source=$source, d.status=$status`, map[string]any{
			"id": target.ID, "raw_id": rawID, "source": "stored\ncopy\r\t\x1b[2J\u0085\u2028.pdf", "status": "done\x07",
		})
		var out, errb bytes.Buffer
		want := fmt.Sprintf("document_id=%s\\x1b[0m status=done\\a noop=true duplicate_of=stored\\ncopy\\r\\t\\x1b[2J\\u0085\\u2028.pdf (%s\\x1b[0m) products_not_applied=%s\\n\\x1b[7m\n", target.ID, target.ID, ref)
		if code := run([]string{"ingest", "-product", rawRef, file}, &out, &errb); code != 0 || out.String() != want {
			t.Fatalf("ingest: exit=%d, stdout=%q, stderr=%q, want %q", code, &out, &errb, want)
		}
	})
}

func TestIngestDateFlagRoundTrip(t *testing.T) {
	st := migrationCommandStore(t)
	const file = "dated-catalogue.txt"
	if err := os.WriteFile(file, []byte("Catalogue with a publication date."), 0o600); err != nil {
		t.Fatal(err)
	}
	var out, errb bytes.Buffer
	args := []string{"ingest", "-date", "2024-03-01T00:30:00+01:00", file}
	if code := run(args, &out, &errb); code != 0 {
		t.Fatalf("ingest -date: exit=%d, stderr=%s", code, errb.String())
	}
	id, _, _ := strings.Cut(strings.TrimPrefix(out.String(), "document_id="), " ")
	t.Cleanup(func() { _ = st.DeleteDocument(context.Background(), id) })
	doc, err := st.Document(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	if doc.Status != graph.StatusDone || doc.DocumentDate == nil || doc.DocumentDate.Format(time.RFC3339) != "2024-02-29T23:30:00Z" ||
		doc.DocumentDateSource == nil || *doc.DocumentDateSource != "caller" {
		t.Fatalf("ingested document = %+v, want done with 2024-02-29T23:30:00Z from caller", doc)
	}
}

func TestIngestDateFlagRejectsInvalidDate(t *testing.T) {
	var out, errb bytes.Buffer
	if code := run([]string{"ingest", "-date", "bad-date", "unused.txt"}, &out, &errb); code != 2 ||
		!strings.Contains(errb.String(), "document_date") {
		t.Fatalf("bad -date: exit=%d, stderr=%s, want a document_date argument error", code, errb.String())
	}
}

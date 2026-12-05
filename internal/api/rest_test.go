package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/alessiosavi/go-knowledge-graph/internal/config"
	"github.com/alessiosavi/go-knowledge-graph/internal/convert"
	"github.com/alessiosavi/go-knowledge-graph/internal/graph"
	"github.com/alessiosavi/go-knowledge-graph/internal/graph/graphtest"
	"github.com/alessiosavi/go-knowledge-graph/internal/ingest"
	"github.com/alessiosavi/go-knowledge-graph/internal/obs"
)

// apiToken is a single alphanumeric token unique per run: text-search
// assertions never depend on the shared accumulated corpus.
func apiToken(t *testing.T) string {
	t.Helper()
	return fmt.Sprintf("apiquark%d", time.Now().UnixNano())
}

// apiSource is a per-run unique document identity for the shared database.
func apiSource(t *testing.T) string {
	t.Helper()
	return fmt.Sprintf("file:api-%s-%d", strings.NewReplacer("/", "-", " ", "-").Replace(t.Name()), time.Now().UnixNano())
}

// fakeSubmitter records the last submission instead of reaching Memgraph.
type fakeSubmitter struct {
	called bool
	in     ingest.Input
	res    ingest.Result
	err    error
}

func (f *fakeSubmitter) Submit(_ context.Context, in ingest.Input) (ingest.Result, error) {
	f.called = true
	f.in = in
	return f.res, f.err
}

func apiHandler(t *testing.T, cfg config.Config, st *graph.Store, sub Submitter) http.Handler {
	t.Helper()
	return NewServer(cfg, st, sub).Handler()
}

func do(t *testing.T, h http.Handler, method, target string, body io.Reader, hdr map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, target, body)
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	return rr
}

func doJSON(t *testing.T, h http.Handler, method, target, body string) *httptest.ResponseRecorder {
	t.Helper()
	return do(t, h, method, target, strings.NewReader(body), map[string]string{"Content-Type": "application/json"})
}

func decode[T any](t *testing.T, rr *httptest.ResponseRecorder) T {
	t.Helper()
	var v T
	if err := json.Unmarshal(rr.Body.Bytes(), &v); err != nil {
		t.Fatalf("decode %q: %v", rr.Body.String(), err)
	}
	return v
}

// TestAuthAppliesToMountedHandlers pins that extra handlers mounted through
// Mount (e.g. the MCP streamable endpoint) sit behind the same bearer
// policy as the built-in routes.
func TestAuthAppliesToMountedHandlers(t *testing.T) {
	noContent := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})

	cfg := config.Config{}
	cfg.Server.APIKey = "sekret"
	secured := NewServer(cfg, nil, nil)
	secured.Mount("/mcp", noContent)
	h := secured.Handler()

	rr := do(t, h, http.MethodPost, "/mcp", strings.NewReader("{}"), map[string]string{"Content-Type": "application/json"})
	if rr.Code != http.StatusUnauthorized {
		t.Errorf("mounted handler without token: code = %d, want 401", rr.Code)
	}
	rr = do(t, h, http.MethodPost, "/mcp", strings.NewReader("{}"), map[string]string{
		"Content-Type":  "application/json",
		"Authorization": "Bearer sekret",
	})
	if rr.Code != http.StatusNoContent {
		t.Errorf("mounted handler with token: code = %d, want the handler's 204", rr.Code)
	}

	// Without a key the mounted handler is reachable directly.
	open := NewServer(config.Config{}, nil, nil)
	open.Mount("/mcp", noContent)
	rr = do(t, open.Handler(), http.MethodPost, "/mcp", strings.NewReader("{}"), map[string]string{"Content-Type": "application/json"})
	if rr.Code != http.StatusNoContent {
		t.Errorf("mounted handler without a configured key: code = %d, want 204", rr.Code)
	}
}

func TestAuthRequiredOnlyWhenKeySet(t *testing.T) {
	// A write query keeps the request store-free: the guard answers 400
	// before any database access, so a wrong 401 is distinguishable.
	writeQuery := `{"query":"MATCH (n) DELETE n"}`

	open := apiHandler(t, config.Config{}, nil, nil)
	rr := doJSON(t, open, http.MethodPost, "/v1/cypher", writeQuery)
	if rr.Code == http.StatusUnauthorized {
		t.Fatalf("no key configured: got 401, want the request to be served")
	}
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("no key configured: code = %d, want the guard's 400", rr.Code)
	}

	cfg := config.Config{}
	cfg.Server.APIKey = "sekret"
	secured := apiHandler(t, cfg, nil, nil)

	rr = doJSON(t, secured, http.MethodPost, "/v1/cypher", writeQuery)
	if rr.Code != http.StatusUnauthorized {
		t.Errorf("missing bearer token: code = %d, want 401", rr.Code)
	}
	rr = do(t, secured, http.MethodPost, "/v1/cypher", strings.NewReader(writeQuery), map[string]string{
		"Content-Type":  "application/json",
		"Authorization": "Bearer wrong",
	})
	if rr.Code != http.StatusUnauthorized {
		t.Errorf("wrong bearer token: code = %d, want 401", rr.Code)
	}
	rr = do(t, secured, http.MethodPost, "/v1/cypher", strings.NewReader(writeQuery), map[string]string{
		"Content-Type":  "application/json",
		"Authorization": "Bearer sekret",
	})
	if rr.Code != http.StatusBadRequest {
		t.Errorf("valid bearer token: code = %d, want the guard's 400 (auth passed)", rr.Code)
	}
	// The bearer scheme is case-insensitive (RFC 7235).
	rr = do(t, secured, http.MethodPost, "/v1/cypher", strings.NewReader(writeQuery), map[string]string{
		"Content-Type":  "application/json",
		"Authorization": "bearer sekret",
	})
	if rr.Code != http.StatusBadRequest {
		t.Errorf("lowercase bearer scheme: code = %d, want the guard's 400 (auth passed)", rr.Code)
	}
}

func TestIngestURLReturnsDocID(t *testing.T) {
	sub := &fakeSubmitter{res: ingest.Result{DocumentID: "doc-url-1"}}
	h := apiHandler(t, config.Config{}, nil, sub)

	rr := doJSON(t, h, http.MethodPost, "/v1/ingest",
		`{"url":"https://example.com/article","source":"src-1","labels":"news","force":true,"domain":" Research / Medicine "}`)
	if rr.Code != http.StatusAccepted {
		t.Fatalf("code = %d, want 202; body %s", rr.Code, rr.Body.String())
	}
	got := decode[ingestResponse](t, rr)
	if got.DocumentID != "doc-url-1" {
		t.Errorf("document_id = %q, want doc-url-1", got.DocumentID)
	}
	if !sub.called {
		t.Fatal("submitter not called")
	}
	if sub.in.Kind != "url" || sub.in.URL != "https://example.com/article" {
		t.Errorf("submitted %+v, want kind=url url=https://example.com/article", sub.in)
	}
	if sub.in.Source != "src-1" || sub.in.Labels != "news" || !sub.in.Force || sub.in.Domain != " Research / Medicine " {
		t.Errorf("submitted %+v, want source/labels/force/domain mapped", sub.in)
	}
}

func TestIngestMultipartFile(t *testing.T) {
	content := "# Note\n\nBody text."
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	fw, err := mw.CreateFormFile("file", "note.md")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fw.Write([]byte(content)); err != nil {
		t.Fatal(err)
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}

	sub := &fakeSubmitter{res: ingest.Result{DocumentID: "doc-file-1"}}
	h := apiHandler(t, config.Config{}, nil, sub)
	rr := do(t, h, http.MethodPost, "/v1/ingest", &buf, map[string]string{"Content-Type": mw.FormDataContentType()})
	if rr.Code != http.StatusAccepted {
		t.Fatalf("code = %d, want 202; body %s", rr.Code, rr.Body.String())
	}
	if got := decode[ingestResponse](t, rr); got.DocumentID != "doc-file-1" {
		t.Errorf("document_id = %q, want doc-file-1", got.DocumentID)
	}
	if sub.in.Kind != "file" || string(sub.in.Bytes) != content {
		t.Errorf("submitted kind=%q bytes=%q, want the uploaded file", sub.in.Kind, sub.in.Bytes)
	}
	if sub.in.Source != "note.md" || sub.in.Domain != "" {
		t.Errorf("submitted %+v, want the default filename and Auto domain", sub.in)
	}

	// An explicit source field overrides the filename.
	var buf2 bytes.Buffer
	mw2 := multipart.NewWriter(&buf2)
	fw2, err := mw2.CreateFormFile("file", "note.md")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = fw2.Write([]byte(content))
	if err := mw2.WriteField("source", "explicit.md"); err != nil {
		t.Fatal(err)
	}
	if err := mw2.WriteField("domain", "d-research"); err != nil {
		t.Fatal(err)
	}
	if err := mw2.Close(); err != nil {
		t.Fatal(err)
	}
	sub2 := &fakeSubmitter{res: ingest.Result{DocumentID: "doc-file-2"}}
	rr = do(t, apiHandler(t, config.Config{}, nil, sub2), http.MethodPost, "/v1/ingest", &buf2, map[string]string{"Content-Type": mw2.FormDataContentType()})
	if rr.Code != http.StatusAccepted {
		t.Fatalf("explicit source: code = %d, body %s", rr.Code, rr.Body.String())
	}
	if sub2.in.Source != "explicit.md" || sub2.in.Domain != "d-research" {
		t.Errorf("submitted %+v, want both explicit form fields", sub2.in)
	}
}

func TestStatusEndpoint(t *testing.T) {
	st := graphtest.Store(t)
	ctx := context.Background()
	res, err := st.UpsertDocument(ctx, graph.DocumentInput{Kind: "file", Source: apiSource(t), Hash: "hash-api-status", Title: "Status doc", Domain: "api-status-domain"})
	if err != nil {
		t.Fatalf("UpsertDocument: %v", err)
	}
	h := apiHandler(t, config.Config{}, st, nil)

	rr := do(t, h, http.MethodGet, "/v1/documents/"+res.ID+"/status", nil, nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("code = %d, body %s", rr.Code, rr.Body.String())
	}
	got := decode[statusResponse](t, rr)
	if got.ID != res.ID || got.Status != "received" || got.Domain != "api-status-domain" {
		t.Errorf("status = %+v, want id=%s status=received", got, res.ID)
	}

	rr = do(t, h, http.MethodGet, "/v1/documents/00000000/status", nil, nil)
	if rr.Code != http.StatusNotFound {
		t.Errorf("unknown id: code = %d, want 404", rr.Code)
	}

	// The status filter must run before the row limit: a newer failed
	// document must not hide older received ones behind an empty page.
	res2, err := st.UpsertDocument(ctx, graph.DocumentInput{Kind: "file", Source: apiSource(t) + "-failed", Hash: "hash-api-status-2"})
	if err != nil {
		t.Fatalf("UpsertDocument: %v", err)
	}
	if err := st.SetStatus(ctx, res2.ID, graph.StatusFailed, "seeded failure"); err != nil {
		t.Fatalf("SetStatus: %v", err)
	}
	rr = do(t, h, http.MethodGet, "/v1/documents?status=received&limit=1", nil, nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("filtered page: code = %d, body %s", rr.Code, rr.Body.String())
	}
	page := decode[documentsResponse](t, rr)
	// The newest received document is ours under the suite's serialized
	// topology; under a parallel test run another writer's fresher
	// document is acceptable — the regression this pins is the empty
	// page the filter-after-limit bug produced.
	if len(page.Documents) != 1 || page.Documents[0].Status != "received" {
		t.Errorf("filtered page = %+v, want one received document, not an empty page", page.Documents)
	}

	// The unfiltered list carries a server-side default cap.
	rr = do(t, h, http.MethodGet, "/v1/documents", nil, nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("default list: code = %d, body %s", rr.Code, rr.Body.String())
	}
	all := decode[documentsResponse](t, rr)
	if len(all.Documents) > 100 {
		t.Errorf("default list returned %d documents, want <= 100", len(all.Documents))
	}
}

func TestSearchEndpoint(t *testing.T) {
	st := graphtest.Store(t)
	ctx := context.Background()
	res, err := st.UpsertDocument(ctx, graph.DocumentInput{Kind: "file", Source: apiSource(t), Hash: "hash-api-search"})
	if err != nil {
		t.Fatalf("UpsertDocument: %v", err)
	}
	tok := apiToken(t)
	text := "The " + tok + " guidance explains the procedure step by step."
	if err := st.PutChunks(ctx, res.ID, []graph.Chunk{{Seq: 0, Text: text, Start: 0, End: len(text)}}); err != nil {
		t.Fatalf("PutChunks: %v", err)
	}
	key := graph.EntityKey(tok)
	if err := st.UpsertExtraction(ctx, res.ID, res.ID+"-c0", "mock:1",
		[]graph.EntityUpsert{{Key: key, Name: tok, Type: "technology"}}, nil); err != nil {
		t.Fatalf("UpsertExtraction: %v", err)
	}

	h := apiHandler(t, config.Config{}, st, nil)
	rr := doJSON(t, h, http.MethodPost, "/v1/search", fmt.Sprintf(`{"query":%q,"kind":"auto"}`, tok))
	if rr.Code != http.StatusOK {
		t.Fatalf("code = %d, body %s", rr.Code, rr.Body.String())
	}
	got := decode[searchResponse](t, rr)
	var foundEntity, foundChunk bool
	for _, hit := range got.Hits {
		if hit.Kind == "entity" && hit.ID == graph.EntityID(key) {
			foundEntity = true
			if hit.DocumentID != "" {
				t.Errorf("entity hit carries document_id = %q, want empty", hit.DocumentID)
			}
		}
		if hit.Kind == "chunk" && hit.ID == res.ID+"-c0" {
			foundChunk = true
			if hit.DocumentID != res.ID {
				t.Errorf("chunk hit document_id = %q, want %s", hit.DocumentID, res.ID)
			}
		}
	}
	if !foundEntity || !foundChunk {
		t.Errorf("hits = %+v, want entity %s and chunk %s", got.Hits, graph.EntityID(key), res.ID+"-c0")
	}
}

func TestSearchPunctuationREST(t *testing.T) {
	st := graphtest.Store(t)
	ctx := context.Background()
	res, err := st.UpsertDocument(ctx, graph.DocumentInput{Kind: "file", Source: apiSource(t), Hash: "hash-api-search-punctuation"})
	if err != nil {
		t.Fatalf("UpsertDocument: %v", err)
	}
	t.Cleanup(func() {
		if err := st.DeleteDocument(ctx, res.ID); err != nil {
			t.Error(err)
		}
	})
	text := "The l'Acme-Max valve and Zorbo's pump meet at a:b. Not here."
	if err := st.PutChunks(ctx, res.ID, []graph.Chunk{{Seq: 0, Text: text, Start: 0, End: len(text)}}); err != nil {
		t.Fatalf("PutChunks: %v", err)
	}
	var ents []graph.EntityUpsert
	for _, name := range []string{"l'Acme-Max", "Zorbo's"} {
		ents = append(ents, graph.EntityUpsert{Key: graph.EntityKey(name + " " + res.ID), Name: name, Type: "organization"})
	}
	if err := st.UpsertExtraction(ctx, res.ID, res.ID+"-c0", "mock:1", ents, nil); err != nil {
		t.Fatalf("UpsertExtraction: %v", err)
	}
	h := apiHandler(t, config.Config{}, st, nil)
	for _, query := range []string{"l'Acme-Max", "Zorbo's", "a:b", "(x", `"x`, "x AND", "Or not", "*", "  Caffè  Ünïcode ", "C++ / Go", "x and", "not", "x aNd", "oR nOt"} {
		for _, kind := range []string{"chunk", "entity", "auto"} {
			t.Run(query+"/"+kind, func(t *testing.T) {
				body, err := json.Marshal(map[string]any{"query": query, "kind": kind, "limit": 100})
				if err != nil {
					t.Fatal(err)
				}
				rr := doJSON(t, h, http.MethodPost, "/v1/search", string(body))
				if rr.Code != http.StatusOK {
					t.Fatalf("code = %d, want 200; body %s", rr.Code, rr.Body.String())
				}
				got := decode[searchResponse](t, rr)
				if query == "*" && len(got.Hits) != 0 {
					t.Errorf("punctuation-only query returned %d hits, want 0", len(got.Hits))
				}
				if query != "l'Acme-Max" && query != "Zorbo's" {
					return
				}
				var foundEntity, foundChunk bool
				for _, hit := range got.Hits {
					for _, ent := range ents {
						if ent.Name == query && hit.Kind == "entity" && hit.ID == graph.EntityID(ent.Key) {
							foundEntity = true
						}
					}
					if hit.Kind == "chunk" && hit.ID == res.ID+"-c0" {
						foundChunk = true
					}
				}
				if kind != "chunk" && !foundEntity {
					t.Error("missing fixture entity")
				}
				if kind != "entity" && !foundChunk {
					t.Error("missing fixture chunk")
				}
			})
		}
	}
}

func TestEntityEndpointExcludesLowConfidenceByDefault(t *testing.T) {
	st := graphtest.Store(t)
	ctx := context.Background()
	res, err := st.UpsertDocument(ctx, graph.DocumentInput{Kind: "file", Source: apiSource(t), Hash: "hash-api-entity"})
	if err != nil {
		t.Fatalf("UpsertDocument: %v", err)
	}
	tok := apiToken(t)
	a := graph.EntityKey("Ada " + tok)
	b := graph.EntityKey("Org " + tok)
	c := graph.EntityKey("Tech " + tok)
	text := "Ada " + tok + " works at Org " + tok + " and uses Tech " + tok + "."
	if err := st.PutChunks(ctx, res.ID, []graph.Chunk{{Seq: 0, Text: text, Start: 0, End: len(text)}}); err != nil {
		t.Fatalf("PutChunks: %v", err)
	}
	facts := []graph.FactUpsert{
		{
			HeadKey: a, TailKey: b, Rel: "works_at", Confidence: 0.9,
			HeadMention: graph.Span{Start: 0, End: 4, Text: "Ada"},
			TailMention: graph.Span{Start: 14, End: 17, Text: "Org"},
		},
		{
			HeadKey: a, TailKey: c, Rel: "uses", Confidence: 0.3, LowConfidence: true,
			HeadMention: graph.Span{Start: 0, End: 4, Text: "Ada"},
			TailMention: graph.Span{Start: 36, End: 40, Text: "Tech"},
		},
	}
	ents := []graph.EntityUpsert{
		{Key: a, Name: "Ada " + tok, Type: "person"},
		{Key: b, Name: "Org " + tok, Type: "organization"},
		{Key: c, Name: "Tech " + tok, Type: "technology"},
	}
	if err := st.UpsertExtraction(ctx, res.ID, res.ID+"-c0", "mock:1", ents, facts); err != nil {
		t.Fatalf("UpsertExtraction: %v", err)
	}
	h := apiHandler(t, config.Config{}, st, nil)

	rr := do(t, h, http.MethodGet, "/v1/entities/"+graph.EntityID(a), nil, nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("code = %d, body %s", rr.Code, rr.Body.String())
	}
	view := decode[entityDTO](t, rr)
	if !hasRel(view, "works_at") {
		t.Errorf("facts = %+v, want works_at", view.Facts)
	}
	if hasRel(view, "uses") {
		t.Errorf("facts = %+v, want the low-confidence uses fact excluded by default", view.Facts)
	}

	rr = do(t, h, http.MethodGet, "/v1/entities/"+url.PathEscape(a)+"?include_low_confidence=true", nil, nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("include_low_confidence: code = %d, body %s", rr.Code, rr.Body.String())
	}
	view = decode[entityDTO](t, rr)
	if !hasRel(view, "uses") {
		t.Errorf("facts = %+v, want uses when opted in", view.Facts)
	}

	rr = do(t, h, http.MethodGet, "/v1/entities/no-such-entity", nil, nil)
	if rr.Code != http.StatusNotFound {
		t.Errorf("unknown entity: code = %d, want 404", rr.Code)
	}
}

func TestEntityTogetherJSON(t *testing.T) {
	st := graphtest.Store(t)
	ctx := context.Background()
	doc, err := st.UpsertDocument(ctx, graph.DocumentInput{Kind: "file", Source: apiSource(t), Hash: "hash-api-together"})
	if err != nil {
		t.Fatalf("UpsertDocument: %v", err)
	}
	tok := apiToken(t)
	x, a := graph.EntityKey("X "+tok), graph.EntityKey("A "+tok)
	ents := []graph.EntityUpsert{
		{Key: x, Name: "X " + tok, Type: "person", Mentions: []graph.MentionSpan{{Start: 0, End: 1, Type: "person"}}},
		{Key: a, Name: "A " + tok, Type: "technology", Mentions: []graph.MentionSpan{{Start: 2, End: 3, Type: "technology"}}},
	}
	for i := 0; i < 3; i++ {
		if err := st.PutChunks(ctx, doc.ID, []graph.Chunk{{Seq: i, Text: "X A", End: 3}}); err != nil {
			t.Fatalf("PutChunks: %v", err)
		}
		if err := st.UpsertExtraction(ctx, doc.ID, fmt.Sprintf("%s-c%d", doc.ID, i), "mock:1", ents, nil); err != nil {
			t.Fatalf("UpsertExtraction: %v", err)
		}
	}
	h := apiHandler(t, config.Config{}, st, nil)
	rr := do(t, h, http.MethodGet, "/v1/entities/"+graph.EntityID(x), nil, nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("code = %d, body %s", rr.Code, rr.Body.String())
	}
	var out struct {
		Together []struct {
			ID           string `json:"id"`
			Key          string `json:"key"`
			Name         string `json:"name"`
			Type         string `json:"type"`
			SharedChunks int    `json:"shared_chunks"`
		} `json:"together"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode %s: %v", rr.Body.String(), err)
	}
	if len(out.Together) != 1 {
		t.Fatalf("together = %+v, want one co-mention", out.Together)
	}
	got := out.Together[0]
	if got.ID != graph.EntityID(a) || got.Key != a || got.Name != "A "+tok || got.Type != "technology" || got.SharedChunks != 3 {
		t.Errorf("together[0] = %+v, want A's reference and 3 shared chunks", got)
	}
	// Re-extract without A so the response has an empty co-mention list.
	for i := 0; i < 3; i++ {
		if err := st.UpsertExtraction(ctx, doc.ID, fmt.Sprintf("%s-c%d", doc.ID, i), "mock:1", ents[:1], nil); err != nil {
			t.Fatalf("UpsertExtraction without A: %v", err)
		}
	}
	rr = do(t, h, http.MethodGet, "/v1/entities/"+graph.EntityID(x), nil, nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("empty together: code = %d, body %s", rr.Code, rr.Body.String())
	}
	if raw := decode[map[string]json.RawMessage](t, rr); string(raw["together"]) != "[]" {
		t.Errorf("empty together = %s, want []", raw["together"])
	}
}

func hasRel(view entityDTO, rel string) bool {
	for _, f := range view.Facts {
		if f.Rel == rel {
			return true
		}
	}
	return false
}

func TestTraverseEndpointReturnsSubgraph(t *testing.T) {
	st := graphtest.Store(t)
	ctx := context.Background()
	res, err := st.UpsertDocument(ctx, graph.DocumentInput{Kind: "file", Source: apiSource(t), Hash: "hash-api-traverse"})
	if err != nil {
		t.Fatalf("UpsertDocument: %v", err)
	}
	tok := apiToken(t)
	a := graph.EntityKey("Ada " + tok)
	b := graph.EntityKey("Org " + tok)
	text := "Ada " + tok + " wrote at Org " + tok + "."
	if err := st.PutChunks(ctx, res.ID, []graph.Chunk{{Seq: 0, Text: text, Start: 0, End: len(text)}}); err != nil {
		t.Fatalf("PutChunks: %v", err)
	}
	ents := []graph.EntityUpsert{
		{Key: a, Name: "Ada " + tok, Type: "person"},
		{Key: b, Name: "Org " + tok, Type: "organization"},
	}
	facts := []graph.FactUpsert{{
		HeadKey: a, TailKey: b, Rel: "works_at", Confidence: 0.9,
		HeadMention: graph.Span{Start: 0, End: 4, Text: "Ada"},
		TailMention: graph.Span{Start: 13, End: 16, Text: "Org"},
	}}
	if err := st.UpsertExtraction(ctx, res.ID, res.ID+"-c0", "mock:1", ents, facts); err != nil {
		t.Fatalf("UpsertExtraction: %v", err)
	}
	h := apiHandler(t, config.Config{}, st, nil)

	rr := doJSON(t, h, http.MethodPost, "/v1/traverse", fmt.Sprintf(`{"entity":%q,"depth":2}`, a))
	if rr.Code != http.StatusOK {
		t.Fatalf("code = %d, body %s", rr.Code, rr.Body.String())
	}
	sub := decode[traverseResponse](t, rr)
	foundEdge := false
	for _, e := range sub.Edges {
		if e.From == a && e.To == b && e.Rel == "works_at" {
			foundEdge = true
		}
	}
	if !foundEdge {
		t.Errorf("edges = %+v, want %s -works_at-> %s", sub.Edges, a, b)
	}
	if len(sub.Nodes) < 2 {
		t.Errorf("nodes = %+v, want both endpoints", sub.Nodes)
	}

	// depth is capped at the agent-tool ceiling.
	rr = doJSON(t, h, http.MethodPost, "/v1/traverse", fmt.Sprintf(`{"entity":%q,"depth":3}`, a))
	if rr.Code != http.StatusBadRequest {
		t.Errorf("depth 3: code = %d, want 400", rr.Code)
	}
}

func TestCypherEndpointDeniesWrite(t *testing.T) {
	h := apiHandler(t, config.Config{}, nil, nil)
	for _, q := range []string{
		`{"query":"MATCH (n) DELETE n"}`,
		`{"query":"MATCH (n) RETURN n; DROP CONSTRAINT ON (n:X) ASSERT n.y IS UNIQUE"}`,
		`{"query":""}`,
		`{"query":"MATCH (d:Document) RETURN d UNION MATCH (e:Entity) RETURN e"}`,
		`{"query":"MATCH (n) RETURN n LIMIT 5 LIMIT 1000"}`,
	} {
		rr := doJSON(t, h, http.MethodPost, "/v1/cypher", q)
		if rr.Code != http.StatusBadRequest {
			t.Errorf("query %s: code = %d, want 400", q, rr.Code)
			continue
		}
		body := decode[errorBody](t, rr)
		if body.Error == "" || body.Detail == "" {
			t.Errorf("query %s: error body = %+v, want error and detail", q, body)
		}
	}
}

// TestIngestErrorClassification pins that store failures surface as 5xx
// (via ingest.ErrStore) while input failures stay 400.
func TestIngestErrorClassification(t *testing.T) {
	storeDown := &fakeSubmitter{err: fmt.Errorf("%w: graph down", ingest.ErrStore)}
	h := apiHandler(t, config.Config{}, nil, storeDown)
	rr := doJSON(t, h, http.MethodPost, "/v1/ingest", `{"text":"hello"}`)
	if rr.Code != http.StatusInternalServerError {
		t.Fatalf("store failure: code = %d, want 500; body %s", rr.Code, rr.Body.String())
	}
	if body := decode[errorBody](t, rr); body.Error != "store_error" {
		t.Errorf("store failure: error = %q, want store_error", body.Error)
	}

	badInput := &fakeSubmitter{err: errors.New("ingest: load: undecodable binary content")}
	rr = doJSON(t, apiHandler(t, config.Config{}, nil, badInput), http.MethodPost, "/v1/ingest", `{"text":"hello"}`)
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("input failure: code = %d, want 400; body %s", rr.Code, rr.Body.String())
	}
	for _, tc := range []struct {
		err   error
		code  int
		retry string
		kind  string
	}{
		{fmt.Errorf("%w: disk unavailable", ingest.ErrSpool), http.StatusInternalServerError, "", "ingest_unavailable"},
		{fmt.Errorf("%w: %w", ingest.ErrSpool, ingest.ErrSpoolFull), http.StatusServiceUnavailable, "30", "ingest_busy"},
		{fmt.Errorf("%w: active worker", ingest.ErrBusy), http.StatusServiceUnavailable, "30", "document_busy"},
	} {
		rr := doJSON(t, apiHandler(t, config.Config{}, nil, &fakeSubmitter{err: tc.err}), http.MethodPost, "/v1/ingest", `{"text":"hello","force":true}`)
		if rr.Code != tc.code || rr.Header().Get("Retry-After") != tc.retry {
			t.Errorf("admission failure: code %d, Retry-After %q; want %d, %q", rr.Code, rr.Header().Get("Retry-After"), tc.code, tc.retry)
		}
		if body := decode[errorBody](t, rr); body.Error != tc.kind {
			t.Errorf("admission failure: error %q, want %q", body.Error, tc.kind)
		}
	}
}

func TestIngestConverterErrors(t *testing.T) {
	for _, tc := range []struct {
		code, retryAfter, response, detail string
		upstreamStatus, wantStatus         int
	}{
		{
			code: "converter_busy", retryAfter: "60", response: "sync wait exceeded", detail: "retry later",
			upstreamStatus: http.StatusGatewayTimeout, wantStatus: http.StatusServiceUnavailable,
		},
		{
			code: "conversion_timeout", detail: "split the file into smaller parts",
			response:       `{"status":"partial_success","errors":[{"error_message":"document timeout exceeded","category":"timeout","page_no":1}]}`,
			upstreamStatus: http.StatusOK, wantStatus: http.StatusBadRequest,
		},
	} {
		t.Run(tc.code, func(t *testing.T) {
			sidecar := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.upstreamStatus)
				fmt.Fprint(w, tc.response)
			}))
			defer sidecar.Close()
			cfg := config.Config{Converter: config.ConverterConfig{Mode: "docling", URL: sidecar.URL}}
			pipe := ingest.NewPipeline(cfg, nil, nil, nil, ingest.DefaultLoader(nil, convert.New(cfg)))

			var body bytes.Buffer
			mw := multipart.NewWriter(&body)
			file, err := mw.CreateFormFile("file", "scan.pdf")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := io.WriteString(file, "%PDF-1.4"); err != nil {
				t.Fatal(err)
			}
			if err := mw.WriteField("force", "true"); err != nil {
				t.Fatal(err)
			}
			if err := mw.Close(); err != nil {
				t.Fatal(err)
			}
			rr := do(t, apiHandler(t, cfg, nil, pipe), http.MethodPost, "/v1/ingest", &body,
				map[string]string{"Content-Type": mw.FormDataContentType()})
			got := decode[errorBody](t, rr)
			if rr.Code != tc.wantStatus || rr.Header().Get("Retry-After") != tc.retryAfter ||
				got.Error != tc.code || !strings.Contains(got.Detail, tc.detail) {
				t.Errorf("status = %d, Retry-After = %q, body = %+v; want %d, %q, %q with %q",
					rr.Code, rr.Header().Get("Retry-After"), got, tc.wantStatus, tc.retryAfter, tc.code, tc.detail)
			}
		})
	}
}

func TestIngestDomainRequestErrors(t *testing.T) {
	for _, value := range []string{`42`, `null`, `[]`, `{}`} {
		sub := &fakeSubmitter{res: ingest.Result{DocumentID: "doc"}}
		rr := doJSON(t, apiHandler(t, config.Config{}, nil, sub), http.MethodPost, "/v1/ingest", `{"text":"hello","domain":`+value+`}`)
		if rr.Code != http.StatusBadRequest || decode[errorBody](t, rr).Error != "invalid_request" || sub.called {
			t.Errorf("domain %s: status %d, body %s, submitted %t", value, rr.Code, rr.Body, sub.called)
		}
	}
	for _, tc := range []struct {
		err    error
		status int
		code   string
	}{
		{&graph.IngestDomainError{Code: "unknown_domain"}, 400, "unknown_domain"},
		{&graph.IngestDomainError{Code: "ambiguous_domain"}, 400, "ambiguous_domain"},
		{&graph.IngestDomainError{Code: "unknown_domain", Conflict: true}, 409, "unknown_domain"},
		{&graph.IngestDomainError{Code: "domain_conflict", Conflict: true}, 409, "domain_conflict"},
		{&graph.IngestDomainError{Code: "document_busy", Conflict: true}, 409, "document_busy"},
		{fmt.Errorf("%w: %w", ingest.ErrStore, graph.ErrSchemaNotV4), 409, "schema_not_v4"},
		{fmt.Errorf("%w: could not connect", ingest.ErrDomainLookup), 503, "store_error"},
	} {
		sub := &fakeSubmitter{err: tc.err}
		rr := doJSON(t, apiHandler(t, config.Config{}, nil, sub), http.MethodPost, "/v1/ingest", `{"text":"hello","domain":"science"}`)
		if rr.Code != tc.status || decode[errorBody](t, rr).Error != tc.code {
			t.Errorf("domain error %v: status %d, body %s, want %d %s", tc.err, rr.Code, rr.Body, tc.status, tc.code)
		}
	}
}

// TestCypherEndpointRejectsExplicitLimitAboveCap pins that the configured
// row cap wins over a query-authored LIMIT — otherwise a caller could
// bypass Limits.CypherRows with "LIMIT 1000000000".
func TestCypherEndpointRejectsExplicitLimitAboveCap(t *testing.T) {
	cfg := config.Config{}
	cfg.Limits.CypherRows = 100
	h := apiHandler(t, cfg, nil, nil) // rejection precedes the store

	rr := doJSON(t, h, http.MethodPost, "/v1/cypher", `{"query":"MATCH (n) RETURN n LIMIT 101"}`)
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("code = %d, want 400; body %s", rr.Code, rr.Body.String())
	}
	if body := decode[errorBody](t, rr); !strings.Contains(body.Detail, "cypher_rows") {
		t.Errorf("detail = %q, want it to name the cypher_rows cap", body.Detail)
	}

	// LIMIT arithmetic would defeat the cap regardless of the literal
	// value; the guard rejects the query.
	rr = doJSON(t, h, http.MethodPost, "/v1/cypher", `{"query":"MATCH (n) RETURN n LIMIT 2 * 1000"}`)
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("arithmetic LIMIT: code = %d, want 400; body %s", rr.Code, rr.Body.String())
	}
	if body := decode[errorBody](t, rr); !strings.Contains(body.Detail, "LIMIT must be") {
		t.Errorf("detail = %q, want the LIMIT-expression rejection", body.Detail)
	}

	// A LIMIT inside the cap passes the guard and reaches the store step.
	rr = doJSON(t, h, http.MethodPost, "/v1/cypher", `{"query":"MATCH (n) RETURN n LIMIT 5"}`)
	if rr.Code != http.StatusServiceUnavailable {
		t.Errorf("small LIMIT: code = %d, want 503 from the nil store (proof the query passed the guard)", rr.Code)
	}

	// A property named "limit" must not suppress the injected cap (it
	// would otherwise uncap the query); the rewritten query reaches the
	// store step like any other.
	rr = doJSON(t, h, http.MethodPost, "/v1/cypher", `{"query":"MATCH (n) WHERE n.limit IS NULL RETURN n"}`)
	if rr.Code != http.StatusServiceUnavailable {
		t.Errorf("n.limit query: code = %d, want 503 (passed the guard with an injected cap)", rr.Code)
	}

	// A query LIMIT within the configured cap is judged against the
	// configured cap, not the request's smaller limit: the request limit
	// only tightens the injected parameter for queries without their own
	// LIMIT.
	rr = doJSON(t, h, http.MethodPost, "/v1/cypher", `{"query":"MATCH (n) RETURN n LIMIT 5","limit":3}`)
	if rr.Code != http.StatusServiceUnavailable {
		t.Errorf("request limit below query LIMIT: code = %d, want 503 (within the configured cap)", rr.Code)
	}
}

// TestCypherEndpointAllowsRead exercises the allowed path end to end: the
// guard rewrites the query with the injected LIMIT, the store runs it and
// the Bolt node becomes a JSON object.
func TestCypherEndpointAllowsRead(t *testing.T) {
	st := graphtest.Store(t)
	ctx := context.Background()
	res, err := st.UpsertDocument(ctx, graph.DocumentInput{Kind: "file", Source: apiSource(t), Hash: "hash-api-cypher", Title: "Cypher doc"})
	if err != nil {
		t.Fatalf("UpsertDocument: %v", err)
	}
	h := apiHandler(t, config.Config{}, st, nil)

	q := fmt.Sprintf(`MATCH (d:Document) WHERE d.id = '%s' RETURN d.id AS id, d AS node, date('2026-01-02') AS day, duration('P1DT2H') AS dur`, res.ID)
	rr := doJSON(t, h, http.MethodPost, "/v1/cypher", fmt.Sprintf(`{"query":%q,"limit":5}`, q))
	if rr.Code != http.StatusOK {
		t.Fatalf("code = %d, body %s", rr.Code, rr.Body.String())
	}
	got := decode[cypherResponse](t, rr)
	if len(got.Rows) != 1 {
		t.Fatalf("rows = %+v, want the seeded document", got.Rows)
	}
	if got.Rows[0]["id"] != res.ID {
		t.Errorf("row id = %v, want %s", got.Rows[0]["id"], res.ID)
	}
	node, ok := got.Rows[0]["node"].(map[string]any)
	if !ok {
		t.Fatalf("node = %v, want a JSON object", got.Rows[0]["node"])
	}
	labels, _ := node["labels"].([]any)
	found := false
	for _, l := range labels {
		if l == "Document" {
			found = true
		}
	}
	if !found {
		t.Errorf("node labels = %v, want Document", labels)
	}

	// Temporal values must not silently blank out: a Date becomes an
	// ISO date string, a Duration a structured amount.
	if day := got.Rows[0]["day"]; day != "2026-01-02" {
		t.Errorf("day = %v (%T), want the ISO date string", day, day)
	}
	dur, ok := got.Rows[0]["dur"].(map[string]any)
	if !ok {
		t.Fatalf("dur = %v (%T), want a structured duration", got.Rows[0]["dur"], got.Rows[0]["dur"])
	}
	if dur["days"] != float64(1) {
		t.Errorf("dur.days = %v, want 1 (P1DT2H)", dur["days"])
	}
}

// TestCypherEndpointSyntaxErrorMapsTo400 pins the client-error
// classification: Memgraph reports syntax errors as Neo.ClientError, which
// must surface as 400 query_failed, not 500.
func TestCypherEndpointSyntaxErrorMapsTo400(t *testing.T) {
	st := graphtest.Store(t)
	h := apiHandler(t, config.Config{}, st, nil)
	rr := doJSON(t, h, http.MethodPost, "/v1/cypher", `{"query":"MATCH (n RETURN n"}`)
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("code = %d, want 400; body %s", rr.Code, rr.Body.String())
	}
	if body := decode[errorBody](t, rr); body.Error != "query_failed" {
		t.Errorf("error = %q, want query_failed", body.Error)
	}
}

// TestCypherEndpointTimeoutMapsTo504 pins the timeout classification: the
// driver reports a connectivity error that does not wrap
// context.DeadlineExceeded, so the handler must consult the request context.
func TestCypherEndpointTimeoutMapsTo504(t *testing.T) {
	st := graphtest.Store(t)
	cfg := config.Config{}
	cfg.Limits.CypherRows = 10
	cfg.Limits.CypherTimeoutMS = 2
	h := apiHandler(t, cfg, st, nil)

	// The aggregation cannot be short-circuited by the injected row cap
	// (LIMIT applies after aggregation), and 2M elements keep the server
	// memory bounded (~140 MB) while taking far longer than the 2 ms
	// deadline to build/count.
	q := `UNWIND range(1, 2000000) AS i RETURN count(i) AS n`
	rr := doJSON(t, h, http.MethodPost, "/v1/cypher", fmt.Sprintf(`{"query":%q}`, q))
	if rr.Code != http.StatusGatewayTimeout {
		t.Fatalf("code = %d, want 504; body %s", rr.Code, rr.Body.String())
	}
	if body := decode[errorBody](t, rr); body.Error != "query_timeout" {
		t.Errorf("error = %q, want query_timeout", body.Error)
	}
}

type timedOutReadStore struct {
	*graph.Store
	budget time.Duration
}

func (timedOutReadStore) RunReadQuery(context.Context, string, map[string]any, int) (graph.QueryResult, error) {
	return graph.QueryResult{}, fmt.Errorf("read query: %w", graph.ErrQueryTimeout)
}

func (s timedOutReadStore) Document(ctx context.Context, _ string) (*graph.Document, error) {
	deadline, ok := ctx.Deadline()
	if !ok {
		return nil, errors.New("document store received no deadline")
	}
	if remaining := time.Until(deadline); remaining > s.budget {
		return nil, fmt.Errorf("document store received %v, want a deadline within %v", remaining, s.budget)
	}
	return nil, fmt.Errorf("read document: %w", graph.ErrQueryTimeout)
}

func TestReadRoutesMapStoreTimeoutTo504(t *testing.T) {
	const budgetMS = 1200
	cfg := config.Config{}
	cfg.Limits.ReadTimeoutMS = budgetMS
	s := NewServer(cfg, nil, nil)
	s.store = timedOutReadStore{budget: budgetMS * time.Millisecond}
	s.SetMetrics(obs.New())
	h := s.Handler()
	for _, tc := range []struct {
		method, path, body, pattern string
	}{
		{"POST", "/v1/cypher", `{"query":"RETURN 1"}`, "POST /v1/cypher"},
		{"GET", "/v1/documents/test-id", "", "GET /v1/documents/{id}"},
	} {
		t.Run(tc.pattern, func(t *testing.T) {
			rr := doJSON(t, h, tc.method, tc.path, tc.body)
			if rr.Code != http.StatusGatewayTimeout {
				t.Fatalf("status = %d, want 504; body %s", rr.Code, rr.Body.String())
			}
			if body := decode[errorBody](t, rr); body.Error != "query_timeout" {
				t.Errorf("error = %q, want query_timeout", body.Error)
			}
			scrape := do(t, h, http.MethodGet, "/metrics", nil, nil).Body.String()
			want := fmt.Sprintf("gkg_request_duration_seconds_count{op=%q,outcome=\"error\",surface=\"rest\"} 1\n", tc.pattern)
			if !strings.Contains(scrape, want) {
				t.Errorf("scrape missing %s", want)
			}
		})
	}
}

// stubEmbedder returns a fixed vector for every query (query-leg stub).
type stubEmbedder struct{ vec []float64 }

func (s stubEmbedder) EmbedQuery(context.Context, string) ([]float64, error) {
	return s.vec, nil
}

// TestHealthEndpoints pins /healthz and the fail-closed /readyz without a
// wired readiness probe.
func TestHealthEndpoints(t *testing.T) {
	cfg := config.Config{}
	cfg.Server.APIKey = "sekret"
	h := apiHandler(t, cfg, nil, nil)
	// Health probes are auth-exempt.
	rr := do(t, h, http.MethodGet, "/healthz", nil, nil)
	if rr.Code != http.StatusOK {
		t.Errorf("healthz = %d, want 200 (and exempt from auth)", rr.Code)
	}
	rr = do(t, h, http.MethodGet, "/readyz", nil, nil)
	if rr.Code != http.StatusServiceUnavailable {
		t.Errorf("readyz without a probe = %d, want 503 (fail-closed)", rr.Code)
	}
}

// TestReadyzFailsWhenMemgraphDown opens a live store, closes it (the
// database is unreachable from this process) and expects 503; while the
// store answers, readiness is 200.
func TestReadyzFailsWhenMemgraphDown(t *testing.T) {
	st := graphtest.Store(t)
	srv := NewServer(config.Config{}, st, nil)
	srv.SetReady(func(ctx context.Context) error { return st.Ping(ctx) })
	h := srv.Handler()

	rr := do(t, h, http.MethodGet, "/readyz", nil, nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("ready = %d, want 200; body %s", rr.Code, rr.Body.String())
	}
	if err := st.Close(context.Background()); err != nil {
		t.Fatalf("close store: %v", err)
	}
	rr = do(t, h, http.MethodGet, "/readyz", nil, nil)
	if rr.Code != http.StatusServiceUnavailable {
		t.Errorf("memgraph down = %d, want 503", rr.Code)
	}
}

// TestMetricsEndpoint pins /metrics serving the wired registry (auth-exempt).
func TestMetricsEndpoint(t *testing.T) {
	m := obs.New()
	m.DocumentStatus("done")
	cfg := config.Config{}
	cfg.Server.APIKey = "sekret"
	srv := NewServer(cfg, nil, nil)
	srv.SetMetrics(m)
	rr := do(t, srv.Handler(), http.MethodGet, "/metrics", nil, nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("metrics = %d, want 200", rr.Code)
	}
	if !strings.Contains(rr.Body.String(), `documents_total{status="done"} 1`) {
		t.Errorf("scrape missing the counter:\n%s", rr.Body.String())
	}
}

// TestSearchEndpointUsesEmbedderWhenEnabled pins the api wiring: with an
// embedder set and a query that matches no name, a vector-seeded entity
// still surfaces through the endpoint.
func TestSearchEndpointUsesEmbedderWhenEnabled(t *testing.T) {
	st := graphtest.Store(t)
	ctx := context.Background()
	const dim = 768
	if err := st.EnsureVectorIndex(ctx, dim); err != nil {
		t.Fatalf("EnsureVectorIndex: %v", err)
	}
	res, err := st.UpsertDocument(ctx, graph.DocumentInput{Kind: "file", Source: apiSource(t), Hash: "hash-api-embed"})
	if err != nil {
		t.Fatalf("UpsertDocument: %v", err)
	}
	tok := apiToken(t)
	text := "The " + tok + " guidance."
	if err := st.PutChunks(ctx, res.ID, []graph.Chunk{{Seq: 0, Text: text, Start: 0, End: len(text)}}); err != nil {
		t.Fatalf("PutChunks: %v", err)
	}
	key := graph.EntityKey(tok)
	if err := st.UpsertExtraction(ctx, res.ID, res.ID+"-c0", "mock:1",
		[]graph.EntityUpsert{{Key: key, Name: tok, Type: "technology"}}, nil); err != nil {
		t.Fatalf("UpsertExtraction: %v", err)
	}
	vec := graphtest.Vector(tok, dim)
	if err := st.SetEntityEmbedding(ctx, graph.EntityID(key), vec); err != nil {
		t.Fatalf("SetEntityEmbedding: %v", err)
	}

	srv := NewServer(config.Config{}, st, nil)
	srv.SetEmbedder(stubEmbedder{vec})
	rr := doJSON(t, srv.Handler(), http.MethodPost, "/v1/search", fmt.Sprintf(`{"query":%q,"kind":"entity"}`, apiToken(t)))
	if rr.Code != http.StatusOK {
		t.Fatalf("code = %d, body %s", rr.Code, rr.Body.String())
	}
	got := decode[searchResponse](t, rr)
	for _, h := range got.Hits {
		if h.ID == graph.EntityID(key) {
			return
		}
	}
	t.Errorf("hits = %+v, want the vector-seeded entity %s", got.Hits, graph.EntityID(key))
}

func TestBodyCaps(t *testing.T) {
	cfg := config.Config{}
	cfg.Ingest.MaxUploadMB = 1
	sub := &fakeSubmitter{res: ingest.Result{DocumentID: "doc-cap"}}
	h := apiHandler(t, cfg, nil, sub)

	big := strings.Repeat("a", 2<<20)
	rr := doJSON(t, h, http.MethodPost, "/v1/ingest", `{"text":"`+big+`"}`)
	if rr.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized JSON: code = %d, want 413; body %s", rr.Code, rr.Body.String())
	}
	if sub.called {
		t.Fatal("submitter called for an oversized JSON body")
	}

	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	fw, err := mw.CreateFormFile("file", "big.md")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fw.Write([]byte(big)); err != nil {
		t.Fatal(err)
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}
	rr = do(t, h, http.MethodPost, "/v1/ingest", &buf, map[string]string{"Content-Type": mw.FormDataContentType()})
	if rr.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized upload: code = %d, want 413; body %s", rr.Code, rr.Body.String())
	}
	if sub.called {
		t.Fatal("submitter called for an oversized upload")
	}
}

type fakeRebuilder struct {
	fakeSubmitter
	res           ingest.RebuildResult
	err           error
	docID, labels string
	called        bool
}

func (f *fakeRebuilder) Rebuild(_ context.Context, docID, labels string) (ingest.RebuildResult, error) {
	f.called, f.docID, f.labels = true, docID, labels
	return f.res, f.err
}

func TestAdminRebuild(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		err        error
		res        ingest.RebuildResult
		code       int
	}{
		{name: "queued and busy", body: `{"document_id":"doc","labels":"news"}`, res: ingest.RebuildResult{Queued: []string{"doc"}, Busy: []string{"busy"}}, code: 202},
		{name: "all defaults", body: `{}`, code: 202},
		{name: "unknown preset", body: `{"labels":"nope"}`, err: errors.New("unknown preset"), code: 400},
		{name: "unknown document", body: `{"document_id":"missing"}`, err: fmt.Errorf("graph: document missing: %w", graph.ErrNotFound), code: 404},
		{name: "not done", body: `{"document_id":"queued"}`, err: fmt.Errorf("graph: reset document queued (chunked): %w", graph.ErrNotDone), code: 409},
		{name: "store unavailable", body: `{}`, err: fmt.Errorf("%w: unavailable", ingest.ErrStore), code: 500},
		{name: "invalid JSON", body: `{`, code: 400},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := config.Config{}
			cfg.Server.APIKey = "internal-test-key"
			rebuild := &fakeRebuilder{res: tc.res, err: tc.err}
			h := NewServer(cfg, nil, rebuild).Handler()
			unauthorized := doJSON(t, h, http.MethodPost, "/v1/admin/rebuild", tc.body)
			if unauthorized.Code != 401 || rebuild.called {
				t.Fatalf("unauthenticated rebuild = %d, called=%v", unauthorized.Code, rebuild.called)
			}
			rr := do(t, h, http.MethodPost, "/v1/admin/rebuild", strings.NewReader(tc.body), map[string]string{
				"Content-Type": "application/json", "Authorization": "Bearer internal-test-key",
			})
			if rr.Code != tc.code {
				t.Fatalf("status = %d, want %d; %s", rr.Code, tc.code, rr.Body.String())
			}
			if tc.name != "invalid JSON" {
				var req struct {
					DocumentID string `json:"document_id"`
					Labels     string `json:"labels"`
				}
				if err := json.Unmarshal([]byte(tc.body), &req); err != nil {
					t.Fatal(err)
				}
				if !rebuild.called || rebuild.docID != req.DocumentID || rebuild.labels != req.Labels {
					t.Fatalf("request not forwarded: %+v", rebuild)
				}
			}
			if tc.code == 202 {
				got := decode[struct {
					Queued int      `json:"queued"`
					Busy   []string `json:"busy"`
				}](t, rr)
				if got.Queued != len(tc.res.Queued) || got.Busy == nil || strings.Contains(rr.Body.String(), "null") {
					t.Fatalf("response = %s", rr.Body.String())
				}
				if len(got.Busy) != len(tc.res.Busy) || (len(got.Busy) > 0 && got.Busy[0] != tc.res.Busy[0]) {
					t.Fatalf("busy IDs = %v, want %v", got.Busy, tc.res.Busy)
				}
			}
		})
	}
}

func TestCandidateNotVisible(t *testing.T) {
	st := graphtest.Store(t)
	ctx := context.Background()
	doc, err := st.UpsertDocument(ctx, graph.DocumentInput{Kind: "file", Source: apiSource(t), Hash: "candidate"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.DeleteDocument(ctx, doc.ID) })
	token := apiToken(t)
	ents := []graph.EntityUpsert{{Key: "zorbo-" + token, Name: "Zorbo", Type: "person"}, {Key: "quillon-" + token, Name: "Quillon Ltd", Type: "organization"}}
	text := "Zorbo joined Quillon Ltd."
	if err := st.PutChunks(ctx, doc.ID, []graph.Chunk{{Seq: 0, Text: text, End: len(text)}}); err != nil {
		t.Fatal(err)
	}
	facts := []graph.FactUpsert{{HeadKey: ents[0].Key, Rel: "joined", TailKey: ents[1].Key, Confidence: 0.9, HeadMention: graph.Span{Start: 0, End: 5}, TailMention: graph.Span{Start: 13, End: 24}}}
	facts[0].JudgeInput = ingest.CanonicalJudgeInput(ingest.FactInput{
		Head: "Zorbo", Rel: "joined", Tail: "Quillon Ltd", Confidence: 0.9, Evidence: text, DocID: doc.ID,
	})
	if err := st.UpsertExtractionOpts(ctx, doc.ID, doc.ID+"-c0", "mock:1", ents, facts, graph.WriteOptions{FactsAsCandidates: true}); err != nil {
		t.Fatal(err)
	}
	h := apiHandler(t, config.Config{}, st, nil)
	rr := do(t, h, http.MethodGet, "/v1/entities/"+graph.EntityID(ents[0].Key)+"?include_low_confidence=true", nil, nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rr.Code, rr.Body.String())
	}
	view := decode[entityDTO](t, rr)
	if len(view.Facts) != 0 || len(view.Together) != 1 || view.Together[0].Key != ents[1].Key {
		t.Fatalf("candidate view = %+v", view)
	}
}

func TestIngestProductRefsJSONValidation(t *testing.T) {
	// Bad IDs must be rejected before a loader or store is needed.
	h := apiHandler(t, config.Config{}, nil, ingest.NewPipeline(config.Config{}, nil, nil, nil, nil))
	for _, value := range []string{`["bare"]`, `["store.test:"]`, `["a:x","b:y","a:x"]`, `null`, `[null]`, `"a:x"`} {
		rr := doJSON(t, h, http.MethodPost, "/v1/ingest", `{"text":"page","products":`+value+`}`)
		if rr.Code != http.StatusBadRequest || !strings.Contains(rr.Body.String(), `"invalid_products"`) {
			t.Errorf("products=%s: status=%d body=%s", value, rr.Code, rr.Body)
		}
	}
}

func TestIngestProductRefsMultipartValidation(t *testing.T) {
	h := apiHandler(t, config.Config{}, nil, ingest.NewPipeline(config.Config{}, nil, nil, nil, nil))
	for _, fields := range []map[string][]string{
		{"products": {"a:x", "a:x"}},
		{"products": {"a:x"}, "products_clear": {"true"}},
	} {
		var body bytes.Buffer
		writer := multipart.NewWriter(&body)
		f, err := writer.CreateFormFile("file", "page.txt")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(f, "a page"); err != nil {
			t.Fatal(err)
		}
		for name, values := range fields {
			for _, value := range values {
				if err := writer.WriteField(name, value); err != nil {
					t.Fatal(err)
				}
			}
		}
		if err := writer.Close(); err != nil {
			t.Fatal(err)
		}
		rr := do(t, h, http.MethodPost, "/v1/ingest", &body, map[string]string{"Content-Type": writer.FormDataContentType()})
		if rr.Code != http.StatusBadRequest || !strings.Contains(rr.Body.String(), `"invalid_products"`) {
			t.Errorf("fields=%v: status=%d body=%s", fields, rr.Code, rr.Body)
		}
	}
}

func TestIngestProductRefsPresence(t *testing.T) {
	sub := &fakeSubmitter{res: ingest.Result{DocumentID: "doc"}}
	h := apiHandler(t, config.Config{}, nil, sub)
	for _, tc := range []struct {
		products string
		want     []string
	}{
		{},
		{products: `,"products":[]`, want: []string{}},
		{products: `,"products":["a:1","b:2"]`, want: []string{"a:1", "b:2"}},
	} {
		rr := doJSON(t, h, http.MethodPost, "/v1/ingest", `{"text":"Page"`+tc.products+`}`)
		if rr.Code != http.StatusAccepted || !reflect.DeepEqual(sub.in.Products, tc.want) {
			t.Errorf("JSON %q: status=%d products=%#v, want %#v", tc.products, rr.Code, sub.in.Products, tc.want)
		}
	}
	for _, tc := range []struct {
		fields map[string][]string
		want   []string
	}{
		{},
		{fields: map[string][]string{"products_clear": {"true"}}, want: []string{}},
		{fields: map[string][]string{"products": {"a:1", "b:2"}}, want: []string{"a:1", "b:2"}},
	} {
		var body bytes.Buffer
		writer := multipart.NewWriter(&body)
		f, err := writer.CreateFormFile("file", "page.txt")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(f, "a page"); err != nil {
			t.Fatal(err)
		}
		for name, values := range tc.fields {
			for _, value := range values {
				if err := writer.WriteField(name, value); err != nil {
					t.Fatal(err)
				}
			}
		}
		if err := writer.Close(); err != nil {
			t.Fatal(err)
		}
		rr := do(t, h, http.MethodPost, "/v1/ingest", &body, map[string]string{"Content-Type": writer.FormDataContentType()})
		if rr.Code != http.StatusAccepted || !reflect.DeepEqual(sub.in.Products, tc.want) {
			t.Errorf("multipart %v: status=%d products=%#v, want %#v", tc.fields, rr.Code, sub.in.Products, tc.want)
		}
	}
}

func TestIngestProductRefsStoreErrorMapping(t *testing.T) {
	for code, status := range map[string]int{
		"products_unknown_store": http.StatusBadRequest,
		"refs_changed_use_force": http.StatusConflict,
		"domain_pin_conflict":    http.StatusConflict,
		"domain_missing":         http.StatusConflict,
	} {
		sub := &fakeSubmitter{err: fmt.Errorf("%w: %w", ingest.ErrStore, &graph.DocumentRefsError{Code: code, Detail: "specific detail"})}
		rr := doJSON(t, apiHandler(t, config.Config{}, nil, sub), http.MethodPost, "/v1/ingest", `{"text":"Page"}`)
		if rr.Code != status || !strings.Contains(rr.Body.String(), `"error":"`+code+`"`) {
			t.Errorf("%s: status=%d body=%s", code, rr.Code, rr.Body.String())
		}
	}
}

func TestIngestDocumentDateREST(t *testing.T) {
	for _, encoding := range []string{"json_text", "json_url", "multipart"} {
		t.Run(encoding, func(t *testing.T) {
			for _, tc := range []struct {
				raw, want string
			}{
				{"", ""},
				{"2024-03-01T00:30:00+01:00", "2024-02-29T23:30:00.000000000Z"},
				{"bad-date", ""},
			} {
				sub := &fakeSubmitter{res: ingest.Result{DocumentID: "doc"}}
				h := apiHandler(t, config.Config{}, nil, sub)
				var rr *httptest.ResponseRecorder
				switch encoding {
				case "multipart":
					var body bytes.Buffer
					writer := multipart.NewWriter(&body)
					file, err := writer.CreateFormFile("file", "page.txt")
					if err != nil {
						t.Fatal(err)
					}
					if _, err := io.WriteString(file, "a page"); err != nil {
						t.Fatal(err)
					}
					if tc.raw != "" {
						if err := writer.WriteField("document_date", tc.raw); err != nil {
							t.Fatal(err)
						}
					}
					if err := writer.Close(); err != nil {
						t.Fatal(err)
					}
					rr = do(t, h, http.MethodPost, "/v1/ingest", &body, map[string]string{"Content-Type": writer.FormDataContentType()})
				default:
					body := `{"text":"a page"`
					if encoding == "json_url" {
						body = `{"url":"https://example.test/page"`
					}
					if tc.raw != "" {
						body += fmt.Sprintf(`,"document_date":%q`, tc.raw)
					}
					rr = doJSON(t, h, http.MethodPost, "/v1/ingest", body+"}")
				}
				if tc.raw == "bad-date" {
					if rr.Code != http.StatusBadRequest || sub.called ||
						!strings.Contains(rr.Body.String(), `"invalid_request"`) || !strings.Contains(rr.Body.String(), "document_date") {
						t.Errorf("invalid document date: status=%d body=%s submitted=%t", rr.Code, rr.Body, sub.called)
					}
				} else if rr.Code != http.StatusAccepted || !sub.called || sub.in.DocumentDate != tc.want {
					t.Errorf("document date %q: status=%d body=%s submitted date=%q, want %q", tc.raw, rr.Code, rr.Body, sub.in.DocumentDate, tc.want)
				}
			}
		})
	}
}

func TestDocumentDateRESTWire(t *testing.T) {
	st := graphtest.Store(t)
	res, err := st.UpsertDocument(t.Context(), graph.DocumentInput{
		Kind: "text", Source: apiSource(t), Hash: "date-rest",
		DocumentDate: "2024-03-01T00:00:00.000000000Z",
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.DeleteDocument(context.Background(), res.ID) })
	h := apiHandler(t, config.Config{}, st, nil)
	rr := do(t, h, http.MethodGet, "/v1/documents?status=received&limit=1", nil, nil)
	out := decode[struct {
		Documents []map[string]any `json:"documents"`
	}](t, rr)
	if rr.Code != http.StatusOK || len(out.Documents) != 1 || out.Documents[0]["id"] != res.ID ||
		out.Documents[0]["document_date"] != "2024-03-01T00:00:00Z" || out.Documents[0]["document_date_source"] != "caller" {
		t.Fatalf("document list = %d %s, want the caller date and origin", rr.Code, rr.Body)
	}
}

func TestDocumentDateRESTWireOmitsAbsentValues(t *testing.T) {
	data, err := json.Marshal(toDocumentDTO(graph.Document{}))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(data, []byte(`"document_date`)) {
		t.Fatalf("absent date fields present in %s", data)
	}
}

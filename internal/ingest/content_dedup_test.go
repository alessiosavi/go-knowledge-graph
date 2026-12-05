package ingest_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alessiosavi/go-knowledge-graph/internal/api"
	"github.com/alessiosavi/go-knowledge-graph/internal/convert"
	"github.com/alessiosavi/go-knowledge-graph/internal/graph"
	"github.com/alessiosavi/go-knowledge-graph/internal/graph/graphtest"
	"github.com/alessiosavi/go-knowledge-graph/internal/ingest"
	"github.com/alessiosavi/go-knowledge-graph/internal/obs"
	"github.com/alessiosavi/go-knowledge-graph/internal/productobs"
	"github.com/alessiosavi/go-knowledge-graph/internal/textclean"
)

type dedupConverter struct {
	calls atomic.Int32
	start func(context.Context)
}

func (c *dedupConverter) Convert(ctx context.Context, body []byte, _, _ string) (string, error) {
	c.calls.Add(1)
	if c.start != nil {
		c.start(ctx)
	}
	if bytes.HasSuffix(body, []byte("revision")) {
		return "A revised manual with a different paragraph.", nil
	}
	return "A manual with an original paragraph.", nil
}

type formatConversion struct {
	filename, contentType, body string
}

type formatConverter struct {
	calls []formatConversion
}

func (c *formatConverter) Convert(_ context.Context, body []byte, filename, contentType string) (string, error) {
	c.calls = append(c.calls, formatConversion{filename, contentType, string(body)})
	return fmt.Sprintf("A document parsed as %s with content type %s.", path.Ext(filename), contentType), nil
}

type dedupTransport map[string]string

func (rt dedupTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	body, ok := rt[req.URL.Path]
	if !ok {
		return nil, fmt.Errorf("unexpected fetch %s", req.URL)
	}
	resp := &http.Response{Request: req, StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}
	if target, redirect := strings.CutPrefix(body, "redirect:"); redirect {
		resp.StatusCode = 302
		resp.Header.Set("Location", target)
	} else {
		contentType := req.URL.Query().Get("type")
		if contentType == "" {
			contentType = "text/plain"
		}
		resp.Header.Set("Content-Type", contentType)
	}
	return resp, nil
}

type dedupGuard struct{}

func (dedupGuard) CheckURL(context.Context, *url.URL) error { return nil }

func contentDedupEnv(t *testing.T, slots int, rt dedupTransport, conv convert.Converter) pipelineEnv {
	t.Helper()
	env := chosenDomainEnv(t)
	if slots > 0 {
		env.cfg.Ingest.SpoolMaxCount = slots
	}
	fetcher := &ingest.Fetcher{Guard: dedupGuard{}, Client: &http.Client{Transport: rt}}
	env.p = ingest.NewPipeline(env.cfg, env.st, env.mock, env.ix, ingest.DefaultLoader(fetcher, conv))
	env.p.SetWriteMode(ingest.WriteModeForSchema(graph.SchemaVersionV4, false))
	return env
}

func dedupInput(t testing.TB, suffix string) ingest.Input {
	return ingest.Input{Source: "partc-refs-dedup-" + suffix, Bytes: []byte("%PDF-1.4 " + t.Name()), Domain: "refs-da"}
}

func submitContent(t *testing.T, env pipelineEnv, in ingest.Input, noop bool) ingest.Result {
	t.Helper()
	res, err := env.p.Submit(t.Context(), in)
	if err != nil || res.Noop != noop || res.DocumentID == "" {
		t.Fatalf("submit %q = %+v, %v, want noop=%v", in.Source, res, err, noop)
	}
	return res
}

func contentDocument(t *testing.T, env pipelineEnv, id string) *graph.Document {
	t.Helper()
	doc, err := env.st.Document(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	return doc
}

func decoderKeyForDocument(t *testing.T, env pipelineEnv, id string) string {
	t.Helper()
	rows, err := env.st.RunReadQuery(t.Context(), `MATCH (d:Document {id:$id}) RETURN coalesce(d.decoder_input_sha256,'') AS digest`,
		map[string]any{"id": id}, 1)
	if err != nil || len(rows.Rows) != 1 {
		t.Fatalf("digest for %s: %+v, %v", id, rows, err)
	}
	return rows.Rows[0]["digest"].(string)
}

func pdfDecoderInputKey(route string, body []byte) string {
	input := append(fmt.Appendf(nil, "%s \"application/pdf\" \".pdf\"\x00%d\x00", route, textclean.Version), body...)
	return fmt.Sprintf("%x", sha256.Sum256(input))
}

func assertConverterCalls(t *testing.T, c *dedupConverter, want int32) {
	t.Helper()
	if got := c.calls.Load(); got != want {
		t.Fatalf("converter calls = %d, want %d", got, want)
	}
}

func TestContentDedupSameAndCrossNameWithFullSpool(t *testing.T) {
	conv := &dedupConverter{}
	env := contentDedupEnv(t, 1, nil, conv)
	metrics := obs.New()
	env.p.SetMetrics(metrics)
	in := dedupInput(t, "original")
	in.Products = []string{refA}
	first := submitContent(t, env, in, false)
	before := contentDocument(t, env, first.DocumentID)
	clone := in
	clone.Source, clone.Products, clone.DocumentDate = "partc-refs-dedup-copy", []string{refA, refA2}, "2024-01-02T00:00:00.000000000Z"
	copied := submitContent(t, env, clone, true)
	if copied.DocumentID != first.DocumentID || copied.DuplicateOf == nil ||
		copied.DuplicateOf.Status != graph.StatusReceived || !slices.Equal(copied.ProductsNotApplied, []string{refA2}) {
		t.Fatalf("cross-name result = %+v, want the in-progress target %s and missing ref %s", copied, first.DocumentID, refA2)
	}
	if after := contentDocument(t, env, first.DocumentID); !reflect.DeepEqual(before, after) {
		t.Fatalf("duplicate modified target: before %+v, after %+v", before, after)
	}
	submitContent(t, env, in, true)
	in.DocumentDate = clone.DocumentDate
	submitContent(t, env, in, true)
	if got := contentDocument(t, env, first.DocumentID).RawDocumentDate; got != in.DocumentDate {
		t.Fatalf("same-source date = %q, want %q", got, in.DocumentDate)
	}
	in.Products = []string{}
	res, err := env.p.Submit(t.Context(), in)
	requireRefError(t, err, "refs_changed_use_force")
	if res.Noop {
		t.Fatal("same-source refs rejection returned a noop")
	}
	assertConverterCalls(t, conv, 1)
	for _, want := range []string{
		`gkg_ingest_duplicates_total{kind="same_source"} 2`,
		`gkg_ingest_duplicates_total{kind="cross_name"} 1`,
	} {
		if !strings.Contains(gather(t, metrics), want) {
			t.Errorf("missing metric %s", want)
		}
	}
	files, err := os.ReadDir(env.cfg.Ingest.SpoolDir)
	if err != nil || len(files) != 1 {
		t.Fatalf("spool files = %v, %v", files, err)
	}
}

func TestContentDedupFileAndURL(t *testing.T) {
	for _, order := range []string{"file-first", "url-first"} {
		t.Run(order, func(t *testing.T) {
			file := dedupInput(t, "pdf")
			file.Source += ".pdf"
			file.Bytes = append([]byte{0xef, 0xbb, 0xbf}, file.Bytes...)
			rt := dedupTransport{"/download.txt": string(file.Bytes)}
			conv := &formatConverter{}
			env := contentDedupEnv(t, 0, rt, conv)
			web := ingest.Input{Source: "partc-refs-dedup-url", URL: "https://example.test/download.txt", Domain: file.Domain}
			fileCall := formatConversion{file.Source, "application/pdf", string(file.Bytes)}
			webCall := formatConversion{"download.pdf", "application/pdf", string(file.Bytes)}
			first, second := file, web
			wantFirst, wantSecond := fileCall, webCall
			if order == "url-first" {
				first, second = second, first
				wantFirst, wantSecond = wantSecond, wantFirst
			}
			target := submitContent(t, env, first, false)
			if res := submitContent(t, env, second, true); res.DocumentID != target.DocumentID || res.DuplicateOf == nil {
				t.Fatalf("duplicate = %+v, want %s", res, target.DocumentID)
			}
			if len(conv.calls) != 1 {
				t.Fatalf("duplicate converted: %+v", conv.calls)
			}
			second.Force = true
			forced := submitContent(t, env, second, false)
			if want := []formatConversion{wantFirst, wantSecond}; !slices.Equal(conv.calls, want) {
				t.Errorf("converter calls = %+v, want %+v", conv.calls, want)
			}
			if got, want := decoderKeyForDocument(t, env, forced.DocumentID), decoderKeyForDocument(t, env, target.DocumentID); got == "" || got != want {
				t.Errorf("forced PDF decoder key = %q, want target's %q", got, want)
			}
			if got, want := decoderKeyForDocument(t, env, target.DocumentID), pdfDecoderInputKey("converter", file.Bytes); got != want {
				t.Errorf("stored PDF decoder key = %q, want %q", got, want)
			}
		})
	}
}

func TestContentDedupDifferentConverterExtensions(t *testing.T) {
	conv := &formatConverter{}
	env := contentDedupEnv(t, 0, nil, conv)
	first := dedupInput(t, "container.docx")
	first.Bytes = []byte("PK\x03\x04" + t.Name())
	second := first
	second.Source = "partc-refs-dedup-container.xlsx"
	firstResult := submitContent(t, env, first, false)
	secondResult := submitContent(t, env, second, false)
	want := []formatConversion{
		{first.Source, "application/zip", string(first.Bytes)},
		{second.Source, "application/zip", string(second.Bytes)},
	}
	if !slices.Equal(conv.calls, want) {
		t.Errorf("converter calls = %+v, want %+v", conv.calls, want)
	}
	firstKey := decoderKeyForDocument(t, env, firstResult.DocumentID)
	secondKey := decoderKeyForDocument(t, env, secondResult.DocumentID)
	if firstKey == "" || secondKey == "" || firstKey == secondKey {
		t.Errorf("decoder keys for .docx and .xlsx = %q and %q, want distinct keys", firstKey, secondKey)
	}
}

func TestContentDedupSameSourceChangedConverterContentType(t *testing.T) {
	conv := &formatConverter{}
	body := "PK\x03\x04" + t.Name()
	env := contentDedupEnv(t, 0, dedupTransport{"/download.docx": body}, conv)
	in := ingest.Input{Source: "partc-refs-dedup-changing-content-type", Domain: "refs-da"}
	const firstType, secondType = "application/zip; profile=word", "application/zip; profile=spreadsheet"
	in.URL = "https://example.test/download.docx?type=" + url.QueryEscape(firstType)
	first := submitContent(t, env, in, false)
	in.URL = "https://example.test/download.docx?type=" + url.QueryEscape(secondType)
	second := submitContent(t, env, in, false)
	want := []formatConversion{{"download.docx", firstType, body}, {"download.docx", secondType, body}}
	if !slices.Equal(conv.calls, want) {
		t.Errorf("converter calls = %+v, want %+v", conv.calls, want)
	}
	if first.DocumentID == second.DocumentID || decoderKeyForDocument(t, env, first.DocumentID) == decoderKeyForDocument(t, env, second.DocumentID) {
		t.Fatalf("changed content type did not create a distinct version and decoder key: %+v, %+v", first, second)
	}
	in.URL = "https://example.test/download.docx?type=" + url.QueryEscape(`Application/ZIP; PROFILE="spreadsheet"`)
	if res := submitContent(t, env, in, true); res.DocumentID != second.DocumentID || res.DuplicateOf != nil || len(conv.calls) != 2 {
		t.Fatalf("equivalent content type = %+v with calls %+v, want same-source noop", res, conv.calls)
	}
}

func TestContentDedupLegacyDigestAndRevision(t *testing.T) {
	conv := &dedupConverter{}
	env := contentDedupEnv(t, 0, nil, conv)
	in := dedupInput(t, "legacy")
	legacy, err := env.st.UpsertDocument(t.Context(), graph.DocumentInput{
		Kind: "file", Source: in.Source, Hash: fmt.Sprintf("%x", sha256.Sum256([]byte("A manual with an original paragraph."))), Domain: in.Domain,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := env.st.SetStatus(t.Context(), legacy.ID, graph.StatusDone, ""); err != nil {
		t.Fatal(err)
	}
	submitContent(t, env, in, true)
	want := pdfDecoderInputKey("converter", in.Bytes)
	if got := decoderKeyForDocument(t, env, legacy.ID); got != want {
		t.Fatalf("legacy digest = %q, want %q", got, want)
	}
	firstBytes := slices.Clone(in.Bytes)
	in.Bytes = append(in.Bytes, []byte(" repackaged")...)
	submitContent(t, env, in, true)
	if got := decoderKeyForDocument(t, env, legacy.ID); got != want {
		t.Fatalf("noop overwrote legacy digest: %s", got)
	}
	copyIn := in
	copyIn.Source, copyIn.Bytes = "partc-refs-dedup-legacy-copy", firstBytes
	submitContent(t, env, copyIn, true)
	assertConverterCalls(t, conv, 2)
	in.Bytes = append(in.Bytes, []byte(" revision")...)
	newer := mustProcess(t, env, in)
	status := contentDocument(t, env, legacy.ID).Status
	if newer.DocumentID == legacy.ID || status != graph.StatusSuperseded {
		t.Fatalf("revision = %+v, legacy status = %s", newer, status)
	}
	copyIn.Source = "partc-refs-dedup-old-copy"
	submitContent(t, env, copyIn, false)
}

func TestContentDedupProductPageRedirect(t *testing.T) {
	for _, match := range []string{"redirect", "product.pdf"} {
		t.Run(match, func(t *testing.T) {
			in := dedupInput(t, "product-file")
			rt := dedupTransport{"/redirect": "redirect:/product.pdf", "/product.pdf": string(in.Bytes)}
			conv := &dedupConverter{}
			env := contentDedupEnv(t, 0, rt, conv)
			uri := os.Getenv(graphtest.URIEnv)
			id := productobs.ProductID("refs-a.test", "refs-a.test:dedup")
			rawRecords(t, uri, fmt.Sprintf(`CREATE (:Product {id:'%s',store:'refs-a.test',product_id:'refs-a.test:dedup',link:'https://EXAMPLE.test/%s/#detail'}) RETURN 1`, id, match))
			t.Cleanup(func() {
				rawRecords(t, uri, fmt.Sprintf(`MATCH (p:Product {id:'%s'}) DETACH DELETE p RETURN 1`, id))
			})
			submitContent(t, env, in, false)
			result := mustProcess(t, env, ingest.Input{Source: "partc-refs-dedup-product-page", URL: "https://example.test/redirect", Domain: in.Domain})
			assertConverterCalls(t, conv, 2)
			product, err := env.st.GetProduct(t.Context(), graph.ProductLookup{ID: id})
			if err != nil || len(product.Pages) != 1 || product.Pages[0].ID != result.DocumentID ||
				!slices.Contains(product.Pages[0].Via, "url") {
				t.Fatalf("product pages = %+v, %v", product.Pages, err)
			}
			owners, err := env.st.DocumentProductLinks(t.Context(), []string{result.DocumentID})
			if err != nil || owners[result.DocumentID].RedirectURL != "https://example.test/product.pdf" {
				t.Fatalf("document product links = %+v, %v", owners, err)
			}
		})
	}
}

func TestContentDedupProductPageSourceOverride(t *testing.T) {
	file := dedupInput(t, "product-source-file")
	conv := &dedupConverter{}
	env := contentDedupEnv(t, 0, dedupTransport{"/download": string(file.Bytes)}, conv)
	uri := os.Getenv(graphtest.URIEnv)
	const source = "https://example.test/canonical-product"
	id := productobs.ProductID("refs-a.test", "refs-a.test:dedup-source")
	rawRecords(t, uri, fmt.Sprintf(`CREATE (:Product {id:'%s',store:'refs-a.test',product_id:'refs-a.test:dedup-source',link:'https://EXAMPLE.test/canonical-product/#detail'}) RETURN 1`, id))
	t.Cleanup(func() {
		rawRecords(t, uri, fmt.Sprintf(`MATCH (p:Product {id:'%s'}) DETACH DELETE p RETURN 1`, id))
	})
	target := submitContent(t, env, file, false)
	// Only the stored source matches, and the domain is resolved by a ref pin.
	result := submitContent(t, env, ingest.Input{Source: source, URL: "https://example.test/download", Products: []string{"refs-a.test:another"}}, false)
	if result.DocumentID == target.DocumentID {
		t.Fatalf("source override reused the file: %+v", result)
	}
	t.Cleanup(func() {
		if err := env.st.DeleteDocument(context.Background(), result.DocumentID); err != nil {
			t.Error(err)
		}
	})
	if err := env.p.Process(t.Context(), result.DocumentID); err != nil {
		t.Fatal(err)
	}
	assertConverterCalls(t, conv, 2)
	product, err := env.st.GetProduct(t.Context(), graph.ProductLookup{ID: id})
	if err != nil || len(product.Pages) != 1 || product.Pages[0].ID != result.DocumentID ||
		!slices.Contains(product.Pages[0].Via, "url") {
		t.Fatalf("product pages = %+v, %v", product.Pages, err)
	}
}

func TestContentDedupRefsAndREST(t *testing.T) {
	in := dedupInput(t, "refs")
	rt := dedupTransport{"/pdf": string(in.Bytes)}
	conv := &dedupConverter{}
	env := contentDedupEnv(t, 0, rt, conv)
	in.Products = []string{refA, refA3}
	target := submitContent(t, env, in, false)
	handler := api.NewServer(env.cfg, env.st, env.p).Handler()
	for _, tc := range []struct {
		name, domain string
		refs         []string
		status       int
		key          string
		want         any
	}{
		{"unknown store", in.Domain, []string{"unknown.test:1"}, 400, "error", "products_unknown_store"},
		{"wrong pin", in.Domain, []string{refB}, 409, "error", "domain_conflict"},
		{"missing pin", "", []string{"refs-missing.test:1"}, 409, "error", "domain_missing"},
		{"invalid ref", in.Domain, []string{"bad-ref"}, 400, "error", "invalid_products"},
		{"duplicate ref", in.Domain, []string{refA, refA}, 400, "error", "invalid_products"},
		{"pinned", "", []string{refA, refA2}, 200, "products_not_applied", []any{refA2}},
		{"clear", in.Domain, []string{}, 200, "products_clear_ignored", true},
		{"subset", in.Domain, []string{refA}, 200, "products_not_applied", []any{}},
		{"equal", in.Domain, []string{refA, refA3}, 200, "products_not_applied", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body, err := json.Marshal(map[string]any{
				"url": "https://example.test/pdf", "source": "partc-refs-dedup-REST", "domain": tc.domain, "products": tc.refs,
			})
			if err != nil {
				t.Fatal(err)
			}
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, "/v1/ingest", bytes.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			handler.ServeHTTP(rec, req)
			var out map[string]any
			if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
				t.Fatal(err)
			}
			if rec.Code != tc.status || !reflect.DeepEqual(out[tc.key], tc.want) {
				t.Fatalf("REST %d %v, want %d with %q=%v", rec.Code, out, tc.status, tc.key, tc.want)
			}
			if tc.status != http.StatusOK {
				if out["duplicate_of"] != nil {
					t.Fatalf("rejection returned duplicate: %v", out)
				}
				return
			}
			if tc.name == "clear" && !reflect.DeepEqual(out["products_not_applied"], []any{}) {
				t.Fatalf("explicit clear missing its empty refs result: %v", out)
			}
			want := map[string]any{"id": target.DocumentID, "source_kind": "file", "source": in.Source, "domain": in.Domain, "status": "received"}
			if out["document_id"] != target.DocumentID || out["noop"] != true || !reflect.DeepEqual(out["duplicate_of"], want) {
				t.Fatalf("REST duplicate shape = %v, want target %+v", out, want)
			}
		})
	}
	assertConverterCalls(t, conv, 1)
	in.Domain, in.Source, in.Products = "", "partc-refs-dedup-automatic", nil
	submitContent(t, env, in, false)
	assertConverterCalls(t, conv, 2)
}

func TestContentDedupForceFailedAndIneligible(t *testing.T) {
	conv := &dedupConverter{}
	rt := dedupTransport{"/html": "<html><body><p>A manual with an original paragraph.</p></body></html>"}
	env := contentDedupEnv(t, 0, rt, conv)
	in := dedupInput(t, "retry")
	first := submitContent(t, env, in, false)
	in.Bytes = append(in.Bytes, []byte(" repackaged")...)
	in.Force = true
	submitContent(t, env, in, false)
	if got, want := decoderKeyForDocument(t, env, first.DocumentID), pdfDecoderInputKey("converter", in.Bytes); got != want {
		t.Fatalf("force digest = %q, want %q", got, want)
	}
	if err := env.st.SetStatus(t.Context(), first.DocumentID, graph.StatusFailed, "test failure"); err != nil {
		t.Fatal(err)
	}
	in.Force = false
	copyIn := in
	copyIn.Source = "partc-refs-dedup-after-failure"
	submitContent(t, env, copyIn, false)
	in.Bytes = append(in.Bytes, []byte(" again")...)
	submitContent(t, env, in, false)
	if got, want := decoderKeyForDocument(t, env, first.DocumentID), pdfDecoderInputKey("converter", in.Bytes); got != want {
		t.Fatalf("retry digest = %q, want %q", got, want)
	}
	copyIn.Source, copyIn.Bytes, copyIn.Force = "partc-refs-dedup-forced-new", in.Bytes, true
	submitContent(t, env, copyIn, false)
	assertConverterCalls(t, conv, 5)
	for _, candidate := range []ingest.Input{
		{Source: "partc-refs-dedup-html-upload", Bytes: []byte(rt["/html"]), Domain: in.Domain},
		{Source: "partc-refs-dedup-html-web", URL: "https://example.test/html", Domain: in.Domain},
		{Source: "partc-refs-dedup-text", Text: "A manual with an original paragraph.", Domain: in.Domain},
		{Source: "partc-refs-dedup-text-copy", Text: "A manual with an original paragraph.", Domain: in.Domain},
	} {
		res := submitContent(t, env, candidate, false)
		if digest := decoderKeyForDocument(t, env, res.DocumentID); digest != "" {
			t.Errorf("ineligible source %s stored digest %s", candidate.Source, digest)
		}
	}
	in.Bytes, in.Force = []byte("A manual with an original paragraph."), true
	submitContent(t, env, in, false)
	if got := decoderKeyForDocument(t, env, first.DocumentID); got != "" {
		t.Errorf("nonbinary force left digest %s", got)
	}
	assertConverterCalls(t, conv, 5)
}

func TestContentDedupConcurrentInitialMissesOneSpoolSlot(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	started := make(chan struct{}, 2)
	release := make(chan struct{})
	conv := &dedupConverter{start: func(ctx context.Context) {
		started <- struct{}{}
		select {
		case <-release:
		case <-ctx.Done():
		}
	}}
	env := contentDedupEnv(t, 1, nil, conv)
	type outcome struct {
		res ingest.Result
		err error
	}
	results := make(chan outcome, 2)
	for _, suffix := range []string{"racer-one", "racer-two"} {
		go func(in ingest.Input) {
			res, err := env.p.Submit(ctx, in)
			results <- outcome{res, err}
		}(dedupInput(t, suffix))
	}
	for range 2 {
		select {
		case <-started:
		case <-ctx.Done():
			t.Fatal("waiting for both submissions to reach conversion")
		case missed := <-results:
			t.Fatalf("submission missed converter barrier: %+v", missed)
		}
	}
	close(release)
	a, b := <-results, <-results
	if a.err != nil || b.err != nil || a.res.Noop == b.res.Noop || a.res.DocumentID != b.res.DocumentID {
		t.Fatalf("results = %+v / %+v, want one new document and its duplicate", a, b)
	}
}

func TestContentDedupFailedSiblingAndForce(t *testing.T) {
	conv := &dedupConverter{}
	env := contentDedupEnv(t, 0, nil, conv)
	in := dedupInput(t, "failed-sibling")
	first := submitContent(t, env, in, false)
	in.Force = true
	submitContent(t, env, in, false)
	assertConverterCalls(t, conv, 2)

	in.Force = false
	revision := in
	revision.Bytes = append(slices.Clone(in.Bytes), []byte(" revision")...)
	failed := submitContent(t, env, revision, false)
	if err := env.st.SetStatus(t.Context(), failed.DocumentID, graph.StatusFailed, "test failure"); err != nil {
		t.Fatal(err)
	}
	same := submitContent(t, env, in, true)
	if same.DocumentID != first.DocumentID || same.DuplicateOf != nil {
		t.Fatalf("same-source fallback = %+v, want %s", same, first.DocumentID)
	}
	retry := submitContent(t, env, revision, false)
	if retry.DocumentID != failed.DocumentID {
		t.Fatalf("failed retry = %+v, want %s", retry, failed.DocumentID)
	}
	assertConverterCalls(t, conv, 5)
}

func TestContentDedupDomainAndExactBytes(t *testing.T) {
	conv := &dedupConverter{}
	env := contentDedupEnv(t, 0, nil, conv)
	in := dedupInput(t, "exact")
	submitContent(t, env, in, false)
	otherDomain := in
	otherDomain.Source, otherDomain.Domain = in.Source+"-other-domain", "refs-db"
	submitContent(t, env, otherDomain, false)
	repacked := in
	repacked.Source, repacked.Bytes = in.Source+"-repacked", append(slices.Clone(in.Bytes), ' ')
	submitContent(t, env, repacked, false)
	assertConverterCalls(t, conv, 3)
}

func TestContentDedupNativePDF(t *testing.T) {
	env := contentDedupEnv(t, 0, nil, nil)
	in := dedupInput(t, "native")
	body, err := os.ReadFile("testdata/sample.pdf")
	if err != nil {
		t.Fatal(err)
	}
	in.Bytes = append([]byte{0xef, 0xbb, 0xbf}, body...)
	target := submitContent(t, env, in, false)
	if got, want := decoderKeyForDocument(t, env, target.DocumentID), pdfDecoderInputKey("native-pdf", body); got != want {
		t.Fatalf("native decoder digest = %q, want %q", got, want)
	}
	in.Source += "-copy"
	in.Bytes = body
	got := submitContent(t, env, in, true)
	if got.DuplicateOf == nil || got.DocumentID != target.DocumentID {
		t.Fatalf("native decoder result = %+v, want duplicate of %s", got, target.DocumentID)
	}
}

func TestContentDedupUpsertRechecksWithoutWriting(t *testing.T) {
	env := contentDedupEnv(t, 0, nil, &dedupConverter{})
	in := dedupInput(t, "upsert")
	target := submitContent(t, env, in, false)
	before := contentDocument(t, env, target.DocumentID)
	candidate := graph.DocumentInput{
		Kind: "file", Source: in.Source + "-late", DecoderInputSHA256: before.DecoderInputSHA256,
		Hash: "different-text-hash", Domain: in.Domain, DomainChosen: true,
		DocumentDate: "2024-01-02T00:00:00.000000000Z", SpoolPayloadDigest: "uncommitted",
	}
	res, err := env.st.UpsertDocument(t.Context(), candidate)
	if err != nil || !res.Noop || res.ID != target.DocumentID || res.DuplicateOf == nil {
		t.Fatalf("serialized upsert = %+v, %v, want duplicate of %s", res, err, target.DocumentID)
	}
	if after := contentDocument(t, env, target.DocumentID); !reflect.DeepEqual(before, after) {
		t.Fatalf("serialized upsert modified the duplicate target: before %+v, after %+v", before, after)
	}
	ids, err := env.st.SameIdentityDocumentIDs(t.Context(), candidate.Kind, candidate.Source)
	if err != nil || len(ids) != 0 {
		t.Fatalf("serialized duplicate created a version: %v, %v", ids, err)
	}
}

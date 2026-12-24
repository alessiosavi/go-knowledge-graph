package main

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestProbeProductMutations(t *testing.T) {
	const id = "edge-fixture.test:1"
	type requestKind struct{ method, kind string }
	requests := make(chan requestKind, 20)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		kind := "upstream"
		defer func() { requests <- requestKind{r.Method, kind} }()
		fetchSite, origin := r.Header.Get("Sec-Fetch-Site"), r.Header.Get("Origin")
		switch {
		case fetchSite == "cross-site" || fetchSite == "same-site":
			kind = fetchSite
			w.WriteHeader(403)
			return
		case origin == "https://evil.example":
			kind = "foreign-origin"
			w.WriteHeader(403)
			return
		case origin == "null":
			kind = "null-origin"
			w.WriteHeader(403)
			return
		}
		if login, pass, ok := r.BasicAuth(); !ok || login != "test" || pass != "pass" {
			kind = "no Basic"
			if strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") {
				kind = "bearer only"
			}
			w.Header().Set("WWW-Authenticate", `Basic realm="test"`)
			w.WriteHeader(401)
			return
		}
		if r.URL.Path != "/v1/products" {
			kind = "closed path"
			w.WriteHeader(404)
			return
		}
		data, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}
		if len(data) > 128<<10 {
			if len(data) != (128<<10)+1 {
				t.Errorf("oversize probe has %d bytes, want 128 KiB + 1", len(data))
			}
			kind = "Content-Length"
			if r.ContentLength == -1 && len(r.TransferEncoding) == 1 && r.TransferEncoding[0] == "chunked" {
				kind = "chunked"
			}
			w.WriteHeader(413)
			return
		}
		switch r.Method {
		case http.MethodPut:
			event := object(data)
			record, _ := event["record"].(map[string]any)
			if event["seq"] != float64(1) || record["product_id"] != id {
				t.Errorf("bad fixture event: %v", event)
			}
		case http.MethodDelete:
			if r.URL.Query().Get("product_id") != id || r.URL.Query().Get("seq") != "1" || len(data) != 0 {
				t.Errorf("bad DELETE fixture: %s", r.URL)
			}
		default:
			t.Errorf("unexpected method %s", r.Method)
		}
		if fetchSite == "same-origin" && origin == "http://"+r.Host {
			kind = "same-origin"
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(409)
		fmt.Fprint(w, `{"error":"release_changed","detail":"release_changed"}`)
	}))
	defer server.Close()
	dir := t.TempDir()
	write(filepath.Join(dir, "auth.curl"), []byte("user = \"test:pass\"\n"))
	write(filepath.Join(dir, "bearer.curl"), []byte("header = \"Authorization: Bearer fixture\"\n"))
	testBinary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(testBinary, "-test.run=^TestProbeProductMutationsHelper$")
	cmd.Env = append(os.Environ(), "EDGECHECK_PRODUCT_PROBE_TEST_DIR="+dir, "EDGECHECK_PRODUCT_PROBE_TEST_URL="+server.URL)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("product probes: %v\n%s", err, out)
	}
	got := map[requestKind]int{}
	for len(requests) > 0 {
		got[<-requests]++
	}
	for _, method := range []string{http.MethodPut, http.MethodDelete} {
		for _, kind := range []string{"upstream", "cross-site", "same-site", "foreign-origin", "null-origin", "no Basic", "bearer only"} {
			key := requestKind{method, kind}
			if got[key] != 1 {
				t.Errorf("%+v got %d probes, want 1", key, got[key])
			}
		}
	}
	for _, kind := range []string{"same-origin", "Content-Length", "chunked", "closed path"} {
		key := requestKind{http.MethodPut, kind}
		if got[key] != 1 {
			t.Errorf("%+v got %d probes, want 1", key, got[key])
		}
	}
}

func TestProbeProductMutationsHelper(t *testing.T) {
	dir := os.Getenv("EDGECHECK_PRODUCT_PROBE_TEST_DIR")
	if dir == "" {
		return
	}
	os.Args = []string{"edgecheck", "product-mutations", dir, os.Getenv("EDGECHECK_PRODUCT_PROBE_TEST_URL")}
	main()
}

func TestProbeStream(t *testing.T) {
	const status = "event: status\ndata: {\"label\":\"Working\"}\n\n"
	const tool = "event: tool\ndata: {}\n\n"
	const delta = "event: delta\ndata: {\"text\":\"Offline answer\"}\n\n"
	const done = "event: done\ndata: {\"answer\":\"Offline answer\",\"evidence\":[],\"steps\":1}\n\n"
	for _, tc := range []struct {
		name, opening, tail, failure string
		code                         int
	}{
		{name: "status first", opening: status, tail: delta + done},
		{name: "tool first", opening: tool, tail: delta + done},
		{name: "opening comment", opening: ": connected\n\n", tail: status + delta + done},
		{name: "multiline data", opening: status, tail: delta + "event: done\ndata: {\ndata: \"answer\":\"Offline answer\",\ndata: \"evidence\":[],\ndata: \"steps\":0\ndata: }\n\n"},
		{name: "incomplete opening", opening: "event: status\n", tail: "data: {}\n\n" + delta + done, failure: "TLS Basic stream first frame before completion"},
		{name: "delta first", opening: delta, tail: done, failure: "stream sent one delta after the first frame"},
		{name: "duplicate delta", opening: status, tail: delta + delta + done, failure: "stream sent one delta after the first frame"},
		{name: "502 with valid frames", opening: status, tail: delta + done, code: http.StatusBadGateway, failure: "TLS Basic stream got HTTP 502, want 200"},
		{name: "invalid delta JSON", opening: status, tail: "event: delta\ndata: invalid-json\n\n" + done, failure: "invalid ask stream delta payload"},
		{name: "invalid done JSON", opening: status, tail: delta + "event: done\ndata: invalid-json\n\n", failure: "invalid ask stream done payload"},
		{name: "missing done fields", opening: status, tail: delta + "event: done\ndata: {\"answer\":\"Offline answer\"}\n\n", failure: "invalid ask stream done payload"},
		{name: "null done evidence", opening: status, tail: delta + "event: done\ndata: {\"answer\":\"Offline answer\",\"evidence\":null,\"steps\":1}\n\n", failure: "invalid ask stream done payload"},
		{name: "string done steps", opening: status, tail: delta + "event: done\ndata: {\"answer\":\"Offline answer\",\"evidence\":[],\"steps\":\"1\"}\n\n", failure: "invalid ask stream done payload"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost || r.URL.Path != "/v1/agent/ask" || r.Header.Get("Accept") != "text/event-stream" {
					t.Errorf("stream request = %s %s Accept: %q", r.Method, r.URL.Path, r.Header.Get("Accept"))
				}
				w.Header().Set("Content-Type", "text/event-stream")
				if tc.code != 0 {
					w.WriteHeader(tc.code)
				}
				fmt.Fprint(w, tc.opening)
				w.(http.Flusher).Flush()
				time.Sleep(750 * time.Millisecond)
				fmt.Fprint(w, tc.tail)
			}))
			defer server.Close()
			dir := t.TempDir()
			write(filepath.Join(dir, "auth.curl"), []byte("user = \"test:pass\"\n"))
			p := &probe{dir: dir, base: server.URL}
			failure := func() (failure any) {
				defer func() { failure = recover() }()
				p.stream()
				return nil
			}()
			if tc.failure == "" {
				if failure != nil {
					t.Fatalf("stream probe failed: %v", failure)
				}
			} else if fmt.Sprint(failure) != tc.failure {
				t.Fatalf("probe failure = %v, want %q", failure, tc.failure)
			}
		})
	}
}

func TestProbeRejectRemovedAgentRoutes(t *testing.T) {
	seen := make(chan string, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen <- r.Method + " " + r.URL.Path
		w.Header().Set("Content-Type", "text/html")
		w.WriteHeader(http.StatusNotFound)
	}))
	defer server.Close()
	dir := t.TempDir()
	write(filepath.Join(dir, "auth.curl"), []byte("user = \"test:pass\"\n"))
	p := &probe{dir: dir, base: server.URL}
	p.rejectRemovedAgentRoutes()
	close(seen)
	var got []string
	for path := range seen {
		got = append(got, path)
	}
	if len(got) != 2 || got[0] != "POST /v1/agent/answer" || got[1] != "POST /v1/agent/ask/stream" {
		t.Fatalf("refusal checks = %v", got)
	}
}

func TestProbeResponsesContextProductIDs(t *testing.T) {
	const path = "/v1/agent/responses"
	const document = "/v1/documents/fixture"
	const domain = "d-12345678"
	const askID = "ask_0123456789abcdef01234567"
	const result = `{"id":"` + askID + `","contract":"gkg-answer/2","status":"completed","conversation_id":"fixture","output_text":"` + offlineStubSummary + `"}`
	steps := []struct {
		method, target string
		code           int
		body           string
	}{
		{http.MethodPost, "/v1/ingest", http.StatusAccepted, `{"document_id":"fixture"}`},
		{http.MethodGet, document + "/status", http.StatusOK, `{"status":"done"}`},
		{http.MethodGet, document, http.StatusOK, `{"domain":"` + domain + `"}`},
		{http.MethodPost, path, http.StatusUnauthorized, ""},
		{http.MethodGet, path, http.StatusNotFound, ""},
		{http.MethodPost, path, http.StatusRequestEntityTooLarge, ""},
		{http.MethodPost, path, http.StatusBadRequest, `{"error":"invalid_context"}`},
		{http.MethodPost, path, http.StatusOK, result},
		{http.MethodGet, path + "/" + askID, http.StatusOK, result},
		{http.MethodGet, path + "/" + askID + "?include=usage", http.StatusOK, `{"usage":{}}`},
		{http.MethodPost, path, http.StatusOK, result},
		{http.MethodDelete, path + "/" + askID, http.StatusNoContent, ""},
		{http.MethodGet, path + "/" + askID, http.StatusNotFound, `{"error":"response_not_found"}`},
		{http.MethodPost, path, http.StatusOK, result},
		{http.MethodDelete, path + "?user=edge-check-visitor", http.StatusNoContent, ""},
		{http.MethodGet, path + "/" + askID, http.StatusNotFound, `{"error":"response_not_found"}`},
		{http.MethodPost, path, http.StatusGatewayTimeout, `{"error":"agent_timeout"}`},
		{http.MethodDelete, document, http.StatusOK, ""},
	}
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		i := int(calls.Add(1)) - 1
		if i >= len(steps) || steps[i].method != r.Method || steps[i].target != r.URL.RequestURI() {
			t.Errorf("unexpected request %d: %s %s", i+1, r.Method, r.URL.RequestURI())
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		step := steps[i]
		if step.code == http.StatusBadRequest {
			var req struct {
				Domain  string `json:"domain"`
				Input   string `json:"input"`
				Context struct {
					ProductIDs []string `json:"product_ids"`
				} `json:"context"`
			}
			wantIDs := []string{"shop.example:1125", "shop.example:1111"}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Domain != domain || req.Input == "" ||
				!slices.Equal(req.Context.ProductIDs, wantIDs) {
				t.Errorf("context probe request = %+v (%v), want product IDs %v for %s", req, err, wantIDs, domain)
			}
			w.Header().Set("Content-Type", "application/json")
		}
		w.Header().Set("WWW-Authenticate", `Basic realm="test"`)
		w.Header().Set("X-Gkg-Ask-Id", askID)
		w.WriteHeader(step.code)
		if step.body != "" {
			fmt.Fprint(w, step.body)
		}
	}))
	defer server.Close()
	dir := t.TempDir()
	write(filepath.Join(dir, "auth.curl"), []byte("user = \"test:pass\"\n"))
	p := &probe{dir: dir, base: server.URL}
	p.responses("Fixture text", answerTimeoutMargin)
	if got := int(calls.Load()); got != len(steps) {
		t.Errorf("probe sent %d requests, want %d", got, len(steps))
	}
}

func TestAnswerTimeoutReachedStub(t *testing.T) {
	const marker = "edge-check answer timeout: delaying completion\n"
	for _, tc := range []struct {
		name   string
		before string
		after  string
		want   bool
	}{
		{name: "fresh delay", before: marker, after: marker + marker, want: true},
		{name: "stale delay", before: marker, after: marker + "model request finished\n"},
		{name: "no delay", after: "model request finished\n"},
		{name: "marker mentioned", after: "unexpected log: " + marker},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := answerTimeoutReachedStub([]byte(tc.before), []byte(tc.after)); got != tc.want {
				t.Errorf("fresh timeout delay = %t, want %t", got, tc.want)
			}
		})
	}
}

func TestProbeCommandCA(t *testing.T) {
	for _, tls := range []bool{false, true} {
		name := "http"
		if tls {
			name = "https"
		}
		t.Run(name, func(t *testing.T) {
			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusOK)
			})
			var server *httptest.Server
			dir := t.TempDir()
			if tls {
				server = httptest.NewTLSServer(handler)
				write(filepath.Join(dir, "ca.crt"), pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}))
			} else {
				server = httptest.NewServer(handler)
			}
			defer server.Close()
			p := &probe{dir: dir, base: server.URL}
			cmd, _, _ := p.command("GET", "/healthz", "", 5)
			found := false
			for i, arg := range cmd.Args {
				if arg == "--cacert" {
					found = true
					if i+1 >= len(cmd.Args) || cmd.Args[i+1] != filepath.Join(dir, "ca.crt") {
						t.Fatal("HTTPS must use the private CA file")
					}
				}
			}
			if found != tls {
				t.Fatalf("--cacert present=%t for %s base", found, name)
			}
			if r := p.request("GET", "/healthz", "", nil); r.code != http.StatusOK {
				t.Fatalf("probe returned HTTP %d", r.code)
			}
		})
	}
}

func TestPasswordRotationProbe(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "edgecheck")
	if out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("build probe: %v: %s", err, out)
	}
	for _, tc := range []struct {
		name        string
		oldCode     int
		newCodes    []int
		wantOK      bool
		newAttempts int64
		message     string
	}{
		{"rotated", 401, []int{200}, true, 1, "after 1 attempt(s)"},
		{"old password still accepted", 200, []int{200}, false, 0, "old password rejected"},
		{"new password rejected", 401, []int{401, 200}, false, 1, "HTTP 401"},
		{"upstream recovers", 401, []int{502, 200}, true, 2, "after 2 attempt(s)"},
		{"auth regression after upstream failure", 401, []int{502, 401, 200}, false, 2, "HTTP 401"},
		{"upstream never recovers", 401, []int{502}, false, -1, "within 30s"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var oldSeen, newSeen atomic.Int64
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				login, password, ok := r.BasicAuth()
				if !ok || login != "edgecheck" || r.Method != "GET" || r.URL.Path != "/v1/documents" {
					t.Error("rotation must authenticate the same login on a protected route")
					w.WriteHeader(400)
					return
				}
				switch password {
				case "old-password":
					oldSeen.Add(1)
					w.WriteHeader(tc.oldCode)
				case "new-password":
					attempt := int(newSeen.Add(1)) - 1
					if attempt >= len(tc.newCodes) {
						attempt = len(tc.newCodes) - 1
					}
					w.WriteHeader(tc.newCodes[attempt])
				default:
					t.Error("unexpected rotation credential")
					w.WriteHeader(400)
				}
			}))
			defer server.Close()
			dir := t.TempDir()
			write(filepath.Join(dir, "old.curl"), []byte("user = \"edgecheck:old-password\"\n"))
			write(filepath.Join(dir, "auth.curl"), []byte("user = \"edgecheck:new-password\"\n"))
			ctx, cancel := context.WithTimeout(context.Background(), 35*time.Second)
			defer cancel()
			started := time.Now()
			out, err := exec.CommandContext(ctx, bin, "rotation", dir, server.URL).CombinedOutput()
			elapsed := time.Since(started)
			if (err == nil) != tc.wantOK {
				t.Fatalf("rotation success=%t, want %t: %s", err == nil, tc.wantOK, out)
			}
			if ctx.Err() != nil || !strings.Contains(string(out), tc.message) {
				t.Fatalf("missing bounded polling outcome %q: %s", tc.message, out)
			}
			if oldSeen.Load() != 1 || tc.newAttempts >= 0 && newSeen.Load() != tc.newAttempts {
				t.Fatalf("wrong credential attempts: old=%d new=%d, want new=%d", oldSeen.Load(), newSeen.Load(), tc.newAttempts)
			}
			if tc.newAttempts == -1 {
				if newSeen.Load() < 2 || elapsed < 30*time.Second || elapsed > 33*time.Second {
					t.Fatalf("must poll until the 30s deadline: attempts=%d elapsed=%s", newSeen.Load(), elapsed)
				}
			} else if elapsed > 3*time.Second || tc.newAttempts == 2 && elapsed < time.Second {
				t.Fatalf("polling must wait 1s between attempts and fail fast on 401: %s", elapsed)
			}
		})
	}
}

func TestRestartRoutingProbe(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "edgecheck")
	if out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("build probe: %v: %s", err, out)
	}
	for _, recoverUpstream := range []bool{true, false} {
		t.Run(fmt.Sprintf("recovers=%t", recoverUpstream), func(t *testing.T) {
			var attempts atomic.Int64
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != "GET" || r.URL.Path != "/v1/documents" {
					t.Error("restart must probe an upstream route")
				}
				if attempts.Add(1) > 1 && recoverUpstream {
					w.WriteHeader(200)
				} else {
					w.WriteHeader(502)
				}
			}))
			defer server.Close()
			dir := t.TempDir()
			write(filepath.Join(dir, "auth.curl"), nil)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			started := time.Now()
			out, err := exec.CommandContext(ctx, bin, "restart-routing", dir, server.URL).CombinedOutput()
			elapsed := time.Since(started)
			if (err == nil) != recoverUpstream || ctx.Err() != nil || attempts.Load() < 2 {
				t.Fatalf("wrong restart outcome: attempts=%d elapsed=%s: %s", attempts.Load(), elapsed, out)
			}
			if recoverUpstream {
				if elapsed < time.Second || elapsed >= 3*time.Second || !strings.Contains(string(out), "after 2 attempt(s)") {
					t.Fatalf("recovery must succeed within 3s and report attempts: %s: %s", elapsed, out)
				}
			} else if elapsed < 3*time.Second || elapsed > 4*time.Second || !strings.Contains(string(out), "within 3s") {
				t.Fatalf("restart deadline must be 3s: %s: %s", elapsed, out)
			}
		})
	}
}

func TestJavaQueryProbeOutsideExcludedBody(t *testing.T) {
	var seen atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if strings.Contains(r.URL.Query().Get("edgecheck_java_query"), "java.lang.Runtime") {
			if r.Method != "POST" || r.URL.Path != "/v1/ingest" {
				t.Error("query probe must exercise a route with a body exclusion")
			}
			var document struct{ Text string }
			if json.Unmarshal(body, &document) != nil || document.Text != "synthetic" || strings.Contains(string(body), "java.lang.Runtime") {
				t.Error("Java query proof requires a benign body")
			}
			seen.Add(1)
		}
		if strings.Contains(strings.ToLower(r.URL.RawPath), "%2e%2e") {
			w.WriteHeader(400)
		} else {
			w.WriteHeader(403)
		}
	}))
	defer server.Close()
	dir := t.TempDir()
	write(filepath.Join(dir, "auth.curl"), nil)
	write(filepath.Join(dir, "attack-marker"), []byte("synthetic-marker"))
	p := &probe{dir: dir, base: server.URL}
	p.attacks("On")
	if seen.Load() != 1 {
		t.Fatal("attack battery must include one Java query probe")
	}
}

func TestClosedRouteResponses(t *testing.T) {
	for _, mode := range []string{"DetectionOnly", "On"} {
		for _, code := range []int{200, 401, 403, 404, 405, 500} {
			want := code == 404 || code == 405 || mode == "On" && code == 403
			if closedRouteResponse(mode, response{code: code}) != want {
				t.Errorf("%s HTTP %d: wrong closed-route verdict", mode, code)
			}
		}
	}
	if closedRouteResponse("On", response{code: 403, headers: http.Header{"Content-Type": {"application/json"}}}) {
		t.Fatal("a gkg JSON response is not an edge rejection")
	}
}

func TestMCPNearCap(t *testing.T) {
	var initializeBytes atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "GET" {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(200)
			http.NewResponseController(w).Flush()
			<-r.Context().Done()
			return
		}
		if r.Method == "DELETE" {
			w.WriteHeader(204)
			return
		}
		body, _ := io.ReadAll(r.Body)
		call := object(body)
		switch call["method"] {
		case "initialize":
			initializeBytes.Store(int64(len(body)))
			w.Header().Set("Mcp-Session-Id", "fixture")
			fmt.Fprint(w, `{"result":{}}`)
		case "notifications/initialized":
			w.WriteHeader(202)
		case "tools/list":
			fmt.Fprint(w, `{"result":{"tools":[{"name":"ingest"},{"name":"status"},{"name":"search"},{"name":"get_entity"},{"name":"get_chunks"},{"name":"traverse"},{"name":"list_documents"},{"name":"cypher"},{"name":"get_product"},{"name":"find_products"},{"name":"list_features"},{"name":"ask"}]}}`)
		default:
			fmt.Fprint(w, `{"result":{}}`)
		}
	}))
	defer server.Close()
	dir := t.TempDir()
	write(filepath.Join(dir, "auth.curl"), nil)
	p := &probe{dir: dir, base: server.URL}
	p.mcp(false)
	if n := initializeBytes.Load(); n != (4<<20)-1024 {
		t.Fatalf("MCP boundary was not exercised: %d bytes", n)
	}
}

func TestNoFilesUpstreamProof(t *testing.T) {
	positive := []byte("{\"msg\":\"http\",\"method\":\"GET\",\"path\":\"/v1/documents\"}\n")
	ingest := []byte("{\"msg\":\"http\",\"method\":\"POST\",\"path\":\"/v1/ingest\"}\n")
	before := append(append([]byte{}, positive...), ingest...)
	if err := noFilesUpstreamProof(before, append(append([]byte{}, before...), positive...)); err != nil {
		t.Fatal("historical requests do not invalidate a fresh positive/negative proof")
	}
	for _, after := range [][]byte{before, append(append(append([]byte{}, before...), positive...), ingest...), positive} {
		if noFilesUpstreamProof(before, after) == nil {
			t.Fatal("missing positive control, new upstream ingest or truncated log accepted")
		}
	}
}

func TestEncodedPathsUpstreamProof(t *testing.T) {
	record := func(method, path string) []byte {
		return append(encode(map[string]string{"msg": "http", "method": method, "path": path}), '\n')
	}
	control := record("GET", "/v1/documents")
	before := append([]byte{}, control...)
	for _, pair := range encodedPathProbes {
		path, err := url.PathUnescape(pair[1])
		if err != nil {
			t.Fatal(err)
		}
		before = append(before, record(pair[0], path)...)
	}
	after := append(append([]byte{}, before...), control...)
	if err := encodedPathsUpstreamProof(before, after); err != nil {
		t.Fatal("historical requests must not invalidate a fresh log proof:", err)
	}
	for _, invalid := range [][]byte{before, control} {
		if encodedPathsUpstreamProof(before, invalid) == nil {
			t.Error("missing positive control or truncated logs accepted")
		}
	}
	for _, pair := range encodedPathProbes {
		decoded, _ := url.PathUnescape(pair[1])
		for _, path := range []string{pair[1], decoded} {
			leak := append(append([]byte{}, after...), record(pair[0], path)...)
			if encodedPathsUpstreamProof(before, leak) == nil {
				t.Errorf("missed upstream leak: %s %s", pair[0], path)
			}
		}
	}
}

func TestProbeBodyBoundaries(t *testing.T) {
	var jsonSizes, fileSizes []int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" {
			fmt.Fprint(w, `{"status":"done","deleted":1}`)
			return
		}
		if r.Header.Get("Content-Type") == "application/json" {
			body, _ := io.ReadAll(r.Body)
			if !json.Valid(body) {
				http.Error(w, "invalid JSON", 400)
				return
			}
			n := int64(len(body))
			jsonSizes = append(jsonSizes, n)
			if n > 4259840 {
				w.WriteHeader(413)
				fmt.Fprint(w, "edge body limit")
				return
			}
		} else {
			reader, err := r.MultipartReader()
			if err != nil {
				t.Error(err)
				return
			}
			part, err := reader.NextPart()
			if err != nil || part.FormName() != "file" {
				t.Error("missing file boundary")
				return
			}
			n, _ := io.Copy(io.Discard, part)
			fileSizes = append(fileSizes, n)
			if r.ContentLength > 21037056 {
				w.WriteHeader(413)
				fmt.Fprint(w, "nginx body limit")
				return
			}
			if r.ContentLength > 20<<20 {
				w.WriteHeader(413)
				fmt.Fprint(w, `{"error":"body_too_large"}`)
				return
			}
		}
		w.WriteHeader(202)
		fmt.Fprint(w, `{"document_id":"boundary"}`)
	}))
	defer server.Close()
	dir := t.TempDir()
	write(filepath.Join(dir, "auth.curl"), nil)
	p := &probe{dir: dir, base: server.URL}
	defer func() {
		if failure := recover(); failure != nil {
			t.Fatalf("boundary probe failed: %v", failure)
		}
	}()
	p.limits()
	p.rejectJSON()
	if fmt.Sprint(jsonSizes) != "[4193280 4259841]" || fmt.Sprint(fileSizes) != "[20970496 20972544 21037057]" {
		t.Fatalf("wrong probe sizes: JSON %v, files %v", jsonSizes, fileSizes)
	}
}

func TestRPCResultDistinguishesSchemaFromErrors(t *testing.T) {
	for _, body := range []string{
		`{"jsonrpc":"2.0","id":1,"result":{"tools":[{"inputSchema":{"properties":{"error":{"type":"string"}}}}]}}`,
		"event: message\ndata: {\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{\"tools\":[]}}\n\n",
	} {
		if _, err := rpcResult([]byte(body)); err != nil {
			t.Fatal("a tool schema's error property is not an RPC failure")
		}
	}
	for _, body := range []string{`{"error":{"code":-1}}`, `{"result":{"isError":true}}`, `not JSON`} {
		if _, err := rpcResult([]byte(body)); err == nil {
			t.Error("failed/malformed RPC accepted")
		}
	}
}

func TestResponsesCallerInLog(t *testing.T) {
	const logs = `{"msg":"http","path":"/v1/agent/responses","ask_id":"ask_other","caller":"edgecheck"}
{"msg":"http","path":"/v1/agent/responses","ask_id":"ask_fixture","caller":"edgecheck"}
`
	if !responsesCallerInLog([]byte(logs), "ask_fixture", "edgecheck") ||
		responsesCallerInLog([]byte(logs), "ask_fixture", "forged") ||
		responsesCallerInLog([]byte(logs), "ask_missing", "edgecheck") {
		t.Fatal("expected the login to match the response's exact ask ID")
	}
}

func TestProbeAskFreeText(t *testing.T) {
	const corpus = "The edge free-text fixture"
	const okJSON = `{"answer":"Offline edge check completed.","evidence":[],"steps":0}`
	const done = "event: done\ndata: " + okJSON + "\n\n"
	const streamError = "event: error\ndata: {\"error\":\"agent_error\"}\n\n"
	for _, tc := range []struct {
		name       string
		failCall   int
		reply      string
		code       int
		wantReason string
	}{
		{name: "all representations complete"},
		{name: "JSON WAF rejection", failCall: 1, code: http.StatusForbidden, wantReason: "HTTP 403"},
		{name: "JSON answer missing", failCall: 1, reply: `{"detail":"Offline edge check completed."}`, wantReason: "invalid ask answer payload"},
		{name: "negotiated SSE error", failCall: 2, reply: streamError, wantReason: "ask stream error"},
		{name: "negotiated SSE ended early", failCall: 2, reply: "event: delta\ndata: {}\n\n", wantReason: "ended before done"},
		{name: "negotiated SSE error after done", failCall: 2, reply: done + streamError, wantReason: "event after done"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				n := int(calls.Add(1))
				var body struct {
					Instructions string
					Context      struct {
						History []struct{ Role, Text string }
					}
				}
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Instructions != corpus ||
					len(body.Context.History) != 6 || body.Context.History[5].Role != "user" ||
					body.Context.History[5].Text != corpus {
					t.Errorf("call %d: body %v, error %v", n, body, err)
				}
				path, accept, reply := "/v1/agent/ask", "application/json", okJSON
				if n > 1 {
					accept, reply = "text/event-stream", done
				}
				if r.Method != http.MethodPost || r.URL.Path != path || r.Header.Get("Accept") != accept {
					t.Errorf("call %d: %s %s Accept %q, want POST %s Accept %q", n, r.Method, r.URL.Path, r.Header.Get("Accept"), path, accept)
				}
				w.Header().Set("Content-Type", accept)
				if n == tc.failCall {
					if tc.code != 0 {
						w.WriteHeader(tc.code)
					}
					reply = tc.reply
				}
				fmt.Fprint(w, reply)
			}))
			defer server.Close()
			dir := t.TempDir()
			write(filepath.Join(dir, "auth.curl"), []byte("user = \"test:pass\"\n"))
			p := &probe{dir: dir, base: server.URL}
			failure := func() (failure any) {
				defer func() { failure = recover() }()
				p.askFreeText(corpus)
				return nil
			}()
			if tc.wantReason == "" {
				if failure != nil || calls.Load() != 2 {
					t.Fatalf("got %d calls and failure %v, want two completed asks", calls.Load(), failure)
				}
			} else if !strings.Contains(fmt.Sprint(failure), tc.wantReason) || int(calls.Load()) != tc.failCall {
				t.Fatalf("got %d calls and failure %v, want %d calls then %q", calls.Load(), failure, tc.failCall, tc.wantReason)
			}
		})
	}
}
